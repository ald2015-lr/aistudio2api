package cluster

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// 账户包（迁移一个账户的全部内容）为 tar.gz，条目依次为：
//   - manifest.json：格式版本、集群协议版本、账户 ID、epoch、来源节点、导出时间、是否带浏览器缓存、各账户文件的 sha256 与大小、
//     registries.json 的 sha256 与大小
//   - account/ 下的账户文件（按名称排序）：account.json、storage-state.json（必需），camoufox-fingerprint.json、runtime-state.json、
//     studio-key.json（有才带），带缓存时另有 camoufox-cache/ 下的普通文件（不带锁文件 .lock）
//   - registries.json：各登记表按账户导出的条目（格式由 app 决定，这里只校验是合法的 JSON）
//
// 只有普通文件条目，没有目录、符号链接、硬链接与设备文件；条目头不带本机的用户名与组名。解包一律写进调用方给的上级目录里的
// 新临时目录（文件 0600、目录 0700），逐项按 manifest 校验大小与 sha256，任何一项不对都删掉临时目录、不留半个目录；只校验不解开
// （VerifyBundle）时同样逐项核对，不写任何文件。
// 账户包里的账户文件原样带着登录状态（storage-state.json 的 Cookie）、账户自带代理（account.json，含代理账号密码）与 AI Studio API Key
// （studio-key.json，有才带），按机密对待：manifest 与错误文案里只有文件名、大小与摘要
const (
	bundleManifestName   = "manifest.json"
	bundleRegistriesName = "registries.json"
	bundleAccountPrefix  = "account/"
	bundleCacheDir       = "camoufox-cache"
	// bundleCacheLock 为浏览器缓存目录里使用者持有的锁文件，不进账户包
	bundleCacheLock = ".lock"
)

// bundleAccountFiles 为账户包里账户文件的白名单：required 为真的必须存在
var bundleAccountFiles = []struct {
	name     string
	required bool
}{
	{"account.json", true},
	{"storage-state.json", true},
	{"camoufox-fingerprint.json", false},
	{"runtime-state.json", false},
	{"studio-key.json", false},
}

// bundleHashedHook 只给测试用（生产为 nil）：WriteBundle 算完清单里的 sha256、开始打包之前调用，测试在这里改动账户文件
var bundleHashedHook func()

// 包内路径（account/ 之后的部分）的上限：每一段不超过文件名上限 255 字节、整条不超过 1024 字节、不超过 32 段。正常导出的路径远在上限之内
// （浏览器缓存不过四五级）；超限的是损坏或构造的包，按无效拒绝（不留到解包时按本机写入错误报出），清单的校验也不会因很深的路径变慢
const (
	maxBundleSegmentBytes = 255
	maxBundlePathBytes    = 1024
	maxBundlePathDepth    = 32
)

// ErrBundleInvalid 表示账户包本身有问题（格式、校验和、大小、路径或与期望不符）：重试同一个包没有用；本机写入失败（如磁盘满）不是它
var ErrBundleInvalid = errors.New("账户包无效")

// Manifest 为账户包的清单（manifest.json）
type Manifest struct {
	Format           int            `json:"format"`
	ClusterProto     string         `json:"cluster_proto"`
	AccountID        string         `json:"account_id"`
	Epoch            uint64         `json:"epoch"`
	SourceNode       string         `json:"source_node"`
	ExportedAt       time.Time      `json:"exported_at"`
	WithCache        bool           `json:"with_cache"`
	Files            []ManifestFile `json:"files"`
	RegistriesSHA256 string         `json:"registries_sha256"`
	RegistriesSize   int64          `json:"registries_size"`
}

// ManifestFile 为账户包里的一个账户文件：Name 为包内路径（account/ 开头），Mode 只作记录（解包一律 0600）
type ManifestFile struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Mode   uint32 `json:"mode"`
}

// Limits 为账户包的大小上限：压缩后的包、解开后的总量、单个账户文件、registries.json、manifest.json 与条目数
type Limits struct {
	MaxCompressed, MaxTotal, MaxFile, MaxRegistries, MaxManifest int64
	MaxEntries                                                   int
}

// DefaultLimits 返回默认上限。不带缓存：压缩后 64 MiB、解开 64 MiB、单个文件 32 MiB、registries 32 MiB、manifest 1 MiB、条目 64；
// 带缓存（浏览器缓存最多 256 MiB）：压缩后与解开都是 384 MiB、manifest 16 MiB、条目 50000，其余相同
func DefaultLimits(withCache bool) Limits {
	limits := Limits{
		MaxCompressed: 64 << 20, MaxTotal: 64 << 20, MaxFile: 32 << 20, MaxRegistries: 32 << 20, MaxManifest: 1 << 20, MaxEntries: 64,
	}
	if withCache {
		limits.MaxCompressed, limits.MaxTotal, limits.MaxManifest, limits.MaxEntries = 384<<20, 384<<20, 16<<20, 50000
	}
	return limits
}

// withDefaults 把没有设置（不大于 0）的上限换成不带缓存的默认值：零值的 Limits 不会变成“不限”
func (limits Limits) withDefaults() Limits {
	defaults := DefaultLimits(false)
	if limits.MaxCompressed <= 0 {
		limits.MaxCompressed = defaults.MaxCompressed
	}
	if limits.MaxTotal <= 0 {
		limits.MaxTotal = defaults.MaxTotal
	}
	if limits.MaxFile <= 0 {
		limits.MaxFile = defaults.MaxFile
	}
	if limits.MaxRegistries <= 0 {
		limits.MaxRegistries = defaults.MaxRegistries
	}
	if limits.MaxManifest <= 0 {
		limits.MaxManifest = defaults.MaxManifest
	}
	if limits.MaxEntries <= 0 {
		limits.MaxEntries = defaults.MaxEntries
	}
	return limits
}

// ExportSpec 为导出一个账户包的输入：AccountDir 为账户目录（调用方已让账户独占、关了 Worker 并把暂存的 Cookie 写盘），
// Registries 为各登记表按账户的条目（JSON）
type ExportSpec struct {
	AccountID, SourceNode string
	Epoch                 uint64
	AccountDir            string
	Registries            []byte
	WithCache             bool
	Now                   time.Time
}

// BundleInfo 为写好的账户包：路径、整个文件的 sha256 与大小、清单
type BundleInfo struct {
	Path, SHA256 string
	Size         int64
	Manifest     Manifest
}

// bundleSource 为要打包的一个账户文件：size 为列出时的大小（只用来先挡下明显超限的文件，清单里的大小以读出的为准）
type bundleSource struct {
	rel  string
	path string
	mode os.FileMode
	size int64
}

// WriteBundle 把账户目录与登记表条目打包写到 target（0600）：同目录临时文件 → fsync → 改名 → fsync 目录，失败时 target 保持原样。
// 先逐个算 sha256 写进 manifest，打包时再算一遍核对（两次之间文件被改动时报错，不写出与清单不符的包）。超过 DefaultLimits(WithCache)
// 的报错（对端同样会拒绝）
func WriteBundle(target string, spec ExportSpec) (_ BundleInfo, err error) {
	defer func() { err = Pathless(err) }()
	if err := ValidAccountID(spec.AccountID); err != nil {
		return BundleInfo{}, err
	}
	if spec.Epoch == 0 {
		return BundleInfo{}, errors.New("账户包的 epoch 必须大于 0")
	}
	if !json.Valid(spec.Registries) {
		return BundleInfo{}, errors.New("登记表条目不是合法的 JSON")
	}
	limits := DefaultLimits(spec.WithCache)
	if int64(len(spec.Registries)) > limits.MaxRegistries {
		return BundleInfo{}, fmt.Errorf("登记表条目超过 %d 字节", limits.MaxRegistries)
	}
	sources, err := collectAccountFiles(spec.AccountDir, spec.WithCache)
	if err != nil {
		return BundleInfo{}, err
	}
	if len(sources)+2 > limits.MaxEntries {
		return BundleInfo{}, fmt.Errorf("账户包条目超过 %d 个", limits.MaxEntries)
	}
	manifest := Manifest{
		Format: BundleFormat, ClusterProto: ProtoVersion(), AccountID: spec.AccountID, Epoch: spec.Epoch,
		SourceNode: spec.SourceNode, ExportedAt: spec.Now.UTC(), WithCache: spec.WithCache, Files: make([]ManifestFile, 0, len(sources)),
	}
	total := int64(len(spec.Registries))
	for _, source := range sources {
		if source.size > limits.MaxFile {
			return BundleInfo{}, fmt.Errorf("账户文件 %s 超过 %d 字节", source.rel, limits.MaxFile)
		}
		sum, size, err := FileSHA256(source.path)
		if err != nil {
			return BundleInfo{}, err
		}
		if size > limits.MaxFile {
			return BundleInfo{}, fmt.Errorf("账户文件 %s 超过 %d 字节", source.rel, limits.MaxFile)
		}
		if total += size; total > limits.MaxTotal {
			return BundleInfo{}, fmt.Errorf("账户包解开后超过 %d 字节", limits.MaxTotal)
		}
		manifest.Files = append(manifest.Files, ManifestFile{
			Name: bundleAccountPrefix + source.rel, SHA256: sum, Size: size, Mode: uint32(source.mode.Perm()),
		})
	}
	registriesSum := sha256.Sum256(spec.Registries)
	manifest.RegistriesSHA256, manifest.RegistriesSize = hex.EncodeToString(registriesSum[:]), int64(len(spec.Registries))
	manifestData, err := json.Marshal(manifest)
	if err != nil {
		return BundleInfo{}, err
	}
	if int64(len(manifestData)) > limits.MaxManifest {
		return BundleInfo{}, fmt.Errorf("账户包清单超过 %d 字节", limits.MaxManifest)
	}
	if bundleHashedHook != nil {
		bundleHashedHook()
	}
	sum, size, err := writeBundleFile(target, manifest, manifestData, sources, spec.Registries, spec.Now)
	if err != nil {
		return BundleInfo{}, err
	}
	return BundleInfo{Path: target, SHA256: sum, Size: size, Manifest: manifest}, nil
}

// collectAccountFiles 按白名单列出要打包的账户文件（按包内路径排序）：必需的缺了报错；白名单里的文件不是普通文件（符号链接等）时报错；
// 带缓存时另列 camoufox-cache 下的普通文件（缓存目录本身是符号链接时整个不带，锁文件、符号链接与路径不合规的文件跳过）
func collectAccountFiles(directory string, withCache bool) ([]bundleSource, error) {
	info, err := os.Lstat(directory)
	if err != nil {
		return nil, fmt.Errorf("读取账户目录: %w", err)
	}
	if !info.IsDir() {
		return nil, errors.New("账户目录不是目录")
	}
	var sources []bundleSource
	for _, file := range bundleAccountFiles {
		filePath := filepath.Join(directory, file.name)
		info, err := os.Lstat(filePath)
		if errors.Is(err, fs.ErrNotExist) {
			if file.required {
				return nil, fmt.Errorf("账户目录缺少 %s", file.name)
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("读取 %s: %w", file.name, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s 不是普通文件", file.name)
		}
		sources = append(sources, bundleSource{rel: file.name, path: filePath, mode: info.Mode(), size: info.Size()})
	}
	if withCache {
		cache, err := collectCacheFiles(directory)
		if err != nil {
			return nil, err
		}
		sources = append(sources, cache...)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].rel < sources[j].rel })
	return sources, nil
}

// collectCacheFiles 列出账户目录下 camoufox-cache 里的普通文件（包内路径带 camoufox-cache/ 前缀）
func collectCacheFiles(directory string) ([]bundleSource, error) {
	root := filepath.Join(directory, bundleCacheDir)
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取浏览器缓存目录: %w", err)
	}
	if !info.IsDir() {
		return nil, nil
	}
	var sources []bundleSource
	err = filepath.WalkDir(root, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.Type().IsRegular() || entry.Name() == bundleCacheLock {
			return nil
		}
		rel, err := filepath.Rel(directory, filePath)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if validBundlePath(rel) != nil {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		sources = append(sources, bundleSource{rel: rel, path: filePath, mode: info.Mode(), size: info.Size()})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("读取浏览器缓存目录: %w", err)
	}
	return sources, nil
}

// writeBundleFile 写出账户包文件，返回整个文件的 sha256 与大小
func writeBundleFile(
	target string, manifest Manifest, manifestData []byte, sources []bundleSource, registries []byte, now time.Time,
) (string, int64, error) {
	directory := filepath.Dir(target)
	temporary, err := os.CreateTemp(directory, "."+filepath.Base(target)+".tmp-*")
	if err != nil {
		return "", 0, fmt.Errorf("创建临时文件: %w", err)
	}
	name := temporary.Name()
	defer os.Remove(name)
	fail := func(err error) (string, int64, error) {
		temporary.Close()
		return "", 0, err
	}
	if err := temporary.Chmod(fileMode); err != nil {
		return fail(fmt.Errorf("设置文件权限: %w", err))
	}
	hasher := sha256.New()
	counter := &countingWriter{}
	compressed := gzip.NewWriter(io.MultiWriter(temporary, hasher, counter))
	archive := tar.NewWriter(compressed)
	if err := writeBundleEntry(archive, bundleManifestName, bytes.NewReader(manifestData), int64(len(manifestData)), now, ""); err != nil {
		return fail(err)
	}
	for index, source := range sources {
		file := manifest.Files[index]
		input, err := os.Open(source.path)
		if err != nil {
			return fail(fmt.Errorf("读取 %s: %w", source.rel, err))
		}
		err = writeBundleEntry(archive, file.Name, input, file.Size, now, file.SHA256)
		input.Close()
		if err != nil {
			return fail(err)
		}
	}
	if err := writeBundleEntry(archive, bundleRegistriesName, bytes.NewReader(registries), int64(len(registries)), now, ""); err != nil {
		return fail(err)
	}
	if err := archive.Close(); err != nil {
		return fail(fmt.Errorf("写入账户包: %w", err))
	}
	if err := compressed.Close(); err != nil {
		return fail(fmt.Errorf("写入账户包: %w", err))
	}
	if err := temporary.Sync(); err != nil {
		return fail(fmt.Errorf("同步账户包: %w", err))
	}
	if err := temporary.Close(); err != nil {
		return "", 0, fmt.Errorf("关闭账户包: %w", err)
	}
	if err := os.Rename(name, target); err != nil {
		return "", 0, fmt.Errorf("改名账户包: %w", err)
	}
	if err := SyncDir(directory); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), counter.size, nil
}

// writeBundleEntry 写一个普通文件条目（0600，不带用户名与组名），正好 size 字节；want 不为空时核对这些字节的 sha256
func writeBundleEntry(archive *tar.Writer, name string, content io.Reader, size int64, now time.Time, want string) error {
	modTime := now.UTC().Truncate(time.Second)
	if modTime.Before(time.Unix(0, 0)) {
		modTime = time.Unix(0, 0).UTC()
	}
	header := &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: int64(fileMode), Size: size, ModTime: modTime}
	if err := archive.WriteHeader(header); err != nil {
		return fmt.Errorf("写入账户包: %w", err)
	}
	hasher := sha256.New()
	if _, err := io.CopyN(archive, io.TeeReader(content, hasher), size); err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%s 在打包时被改动（变短了）", name)
		}
		return fmt.Errorf("写入账户包: %w", err)
	}
	if want != "" && hex.EncodeToString(hasher.Sum(nil)) != want {
		return fmt.Errorf("%s 在打包时被改动", name)
	}
	return nil
}

// countingWriter 统计写过的字节数
type countingWriter struct{ size int64 }

func (writer *countingWriter) Write(data []byte) (int, error) {
	writer.size += int64(len(data))
	return len(data), nil
}

// Expect 为解包时对账户包的期望：账户 ID 与 epoch 必须与清单相同；SHA256 不为空时整个文件的 sha256 必须相同
type Expect struct {
	AccountID string
	Epoch     uint64
	SHA256    string
}

// Extracted 为解开的账户包：Dir 为上级目录里的临时目录 .tmp-<id>-*（里面就是账户目录的内容，由调用方改名到位或删除），
// Registries 为 registries.json 的原文
type Extracted struct {
	Dir        string
	Manifest   Manifest
	Registries []byte
}

// ExtractBundle 校验并解开账户包到 parent 下的新临时目录。拒绝：整个文件的 sha256 不符、压缩后或解开后超过上限、第一个条目不是清单、
// 清单的格式、协议版本、账户 ID、epoch 与期望不符、清单列出的路径不合规（绝对路径、..、反斜杠、控制字符、不在白名单、重复、文件挡着
// 另一个文件的上级目录）、条目不是普通文件（目录、符号链接、硬链接、设备文件、管道）、条目不在清单里或重复、大小与 sha256 不符、
// 清单列出的文件缺失。这些都返回 ErrBundleInvalid；本机读写失败（如读包时 I/O 错误、磁盘满）原样返回。任何失败都删掉临时目录。错误文案
// 不带服务器上的绝对路径（见 Pathless）
func ExtractBundle(bundlePath string, expect Expect, parent string, limits Limits) (_ Extracted, err error) {
	defer func() { err = Pathless(err) }()
	limits = limits.withDefaults()
	file, err := openBundle(bundlePath, expect, limits)
	if err != nil {
		return Extracted{}, err
	}
	defer file.Close()
	directory, err := os.MkdirTemp(parent, ".tmp-"+expect.AccountID+"-*")
	if err != nil {
		return Extracted{}, fmt.Errorf("创建解包目录: %w", err)
	}
	source := &bundleReader{reader: io.LimitReader(file, limits.MaxCompressed)}
	extracted, err := extractBundle(source, expect, directory, limits)
	if err != nil {
		os.RemoveAll(directory)
		return Extracted{}, source.local(err)
	}
	extracted.Dir = directory
	return extracted, nil
}

// VerifyBundle 校验账户包而不解开：规则与 ExtractBundle 完全相同，账户文件的内容按清单核对大小与 sha256 之后丢弃，不写任何文件——本机没有
// 可写空间时也能校验（迁出的补记，见 app 的 recoverDetached：写 epoch 表失败最常见的原因正是磁盘满）。返回清单与整个文件的 sha256、大小
// （Path 为 bundlePath）。账户包本身的问题返回 ErrBundleInvalid，读文件失败原样返回。错误文案不带服务器上的绝对路径
func VerifyBundle(bundlePath string, expect Expect, limits Limits) (_ BundleInfo, err error) {
	defer func() { err = Pathless(err) }()
	limits = limits.withDefaults()
	file, err := openBundle(bundlePath, expect, limits)
	if err != nil {
		return BundleInfo{}, err
	}
	defer file.Close()
	hasher := sha256.New()
	counter := &countingWriter{}
	source := &bundleReader{reader: io.TeeReader(io.LimitReader(file, limits.MaxCompressed), io.MultiWriter(hasher, counter))}
	extracted, err := extractBundle(source, expect, "", limits)
	if err == nil {
		// 解包只读到压缩流用到的地方：其余字节（gzip 的结尾与填充）也算进整个文件的 sha256 与大小
		if _, copyErr := io.Copy(io.Discard, source); copyErr != nil {
			err = fmt.Errorf("读取账户包: %w", copyErr)
		}
	}
	if err != nil {
		return BundleInfo{}, source.local(err)
	}
	return BundleInfo{Path: bundlePath, SHA256: hex.EncodeToString(hasher.Sum(nil)), Size: counter.size, Manifest: extracted.Manifest}, nil
}

// openBundle 打开账户包并做解包之前的检查（ExtractBundle 与 VerifyBundle 共用）：账户 ID 合规、是普通文件、压缩后不超过上限，
// expect.SHA256 不为空时整个文件的 sha256 相同（核对之后回到开头）。返回的文件由调用方关闭
func openBundle(bundlePath string, expect Expect, limits Limits) (_ *os.File, err error) {
	if err := ValidAccountID(expect.AccountID); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBundleInvalid, err)
	}
	file, err := os.Open(bundlePath)
	if err != nil {
		return nil, fmt.Errorf("打开账户包: %w", err)
	}
	defer func() {
		if err != nil {
			file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("读取账户包: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: 不是普通文件", ErrBundleInvalid)
	}
	if info.Size() > limits.MaxCompressed {
		return nil, fmt.Errorf("%w: 压缩后超过 %d 字节", ErrBundleInvalid, limits.MaxCompressed)
	}
	if expect.SHA256 != "" {
		hasher := sha256.New()
		if _, err := io.Copy(hasher, io.LimitReader(file, limits.MaxCompressed+1)); err != nil {
			return nil, fmt.Errorf("读取账户包: %w", err)
		}
		if hex.EncodeToString(hasher.Sum(nil)) != strings.ToLower(strings.TrimSpace(expect.SHA256)) {
			return nil, fmt.Errorf("%w: 文件的 sha256 与期望不符", ErrBundleInvalid)
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("读取账户包: %w", err)
		}
	}
	return file, nil
}

// bundleReader 记下读账户包文件时的第一个错误（io.EOF 以外）：解压、解包读不下去时据此分开本机读文件失败与账户包本身的问题（gzip 与 tar
// 会把底层的读错误报成格式错误）
type bundleReader struct {
	reader io.Reader
	err    error
}

func (r *bundleReader) Read(data []byte) (int, error) {
	count, err := r.reader.Read(data)
	if err != nil && !errors.Is(err, io.EOF) && r.err == nil {
		r.err = err
	}
	return count, err
}

// local 返回解包失败时报给调用方的错误：读账户包文件出过错时报本机读文件失败（不是 ErrBundleInvalid），否则原样
func (r *bundleReader) local(err error) error {
	if r.err != nil {
		return fmt.Errorf("读取账户包: %w", r.err)
	}
	return err
}

// shownNameBytes 为错误文案里包内路径（与清单里其他来自对端的字符串）的字节上限：损坏或构造的包里可能很长，文案只带开头一段
const shownNameBytes = 160

// shownName 返回错误文案里显示的包内路径：超过 shownNameBytes 时截断（不切坏 UTF-8）并标出原长
func shownName(name string) string {
	if len(name) <= shownNameBytes {
		return name
	}
	cut := shownNameBytes
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return fmt.Sprintf("%s…（共 %d 字节）", name[:cut], len(name))
}

// bundleInvalid 返回带 ErrBundleInvalid 的错误
func bundleInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBundleInvalid, fmt.Sprintf(format, args...))
}

// localWriteError 为解包时写本机文件的错误（如磁盘满），与账户包本身的问题分开返回
type localWriteError struct{ err error }

func (e *localWriteError) Error() string { return e.err.Error() }
func (e *localWriteError) Unwrap() error { return e.err }

// extractBundle 读取 tar.gz 流，按清单逐项校验并写进 directory；directory 为空时只校验（账户文件的内容核对之后丢弃，不写任何文件，
// 见 VerifyBundle）
func extractBundle(stream io.Reader, expect Expect, directory string, limits Limits) (Extracted, error) {
	verifyOnly := directory == ""
	if !verifyOnly {
		if err := os.Chmod(directory, dirMode); err != nil {
			return Extracted{}, fmt.Errorf("设置解包目录权限: %w", err)
		}
	}
	compressed, err := gzip.NewReader(stream)
	if err != nil {
		return Extracted{}, bundleInvalid("不是 gzip: %v", err)
	}
	defer compressed.Close()
	// 解压出的字节数另设上限：条目内容已按清单限制，再给每个条目留 4 KiB 的条目头（含长路径的扩展头），超过即按截断处理，
	// 构造出来的大量扩展头也解压不了几十 GB
	archive := tar.NewReader(io.LimitReader(compressed, limits.MaxTotal+limits.MaxManifest+int64(limits.MaxEntries+2)*4096))
	next := func() (*tar.Header, error) {
		header, err := archive.Next()
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, bundleInvalid("读取条目: %v", err)
		}
		return header, err
	}
	header, err := next()
	if errors.Is(err, io.EOF) {
		return Extracted{}, bundleInvalid("没有条目")
	}
	if err != nil {
		return Extracted{}, err
	}
	if header.Name != bundleManifestName || header.Typeflag != tar.TypeReg {
		return Extracted{}, bundleInvalid("第一个条目不是 %s", bundleManifestName)
	}
	if header.Size < 0 || header.Size > limits.MaxManifest {
		return Extracted{}, bundleInvalid("清单超过 %d 字节", limits.MaxManifest)
	}
	manifestData, err := io.ReadAll(io.LimitReader(archive, header.Size))
	if err != nil || int64(len(manifestData)) != header.Size {
		return Extracted{}, bundleInvalid("读取清单失败")
	}
	var manifest Manifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return Extracted{}, bundleInvalid("清单不是合法的 JSON: %v", err)
	}
	files, err := manifest.validate(expect, limits)
	if err != nil {
		return Extracted{}, err
	}
	seen := make(map[string]bool, len(files)+1)
	directories := map[string]bool{directory: true}
	var registries []byte
	entries := 1
	for {
		header, err := next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Extracted{}, err
		}
		if entries++; entries > limits.MaxEntries {
			return Extracted{}, bundleInvalid("条目超过 %d 个", limits.MaxEntries)
		}
		if header.Typeflag != tar.TypeReg {
			return Extracted{}, bundleInvalid("条目 %q 不是普通文件", shownName(header.Name))
		}
		if seen[header.Name] {
			return Extracted{}, bundleInvalid("条目 %q 重复", shownName(header.Name))
		}
		seen[header.Name] = true
		if header.Name == bundleRegistriesName {
			if header.Size != manifest.RegistriesSize {
				return Extracted{}, bundleInvalid("%s 的大小与清单不符", bundleRegistriesName)
			}
			var buffer bytes.Buffer
			if err := copyBundleEntry(&buffer, archive, header.Name, header.Size, manifest.RegistriesSHA256); err != nil {
				return Extracted{}, err
			}
			registries = buffer.Bytes()
			continue
		}
		file, listed := files[header.Name]
		if !listed {
			return Extracted{}, bundleInvalid("条目 %q 不在清单里", shownName(header.Name))
		}
		if header.Size != file.Size {
			return Extracted{}, bundleInvalid("%s 的大小与清单不符", shownName(header.Name))
		}
		if verifyOnly {
			if err := copyBundleEntry(io.Discard, archive, header.Name, header.Size, file.SHA256); err != nil {
				return Extracted{}, err
			}
			continue
		}
		rel := strings.TrimPrefix(header.Name, bundleAccountPrefix)
		destination := filepath.Join(directory, filepath.FromSlash(rel))
		if err := makeParents(directory, destination, directories); err != nil {
			return Extracted{}, err
		}
		output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
		if err != nil {
			return Extracted{}, &localWriteError{fmt.Errorf("创建 %s: %w", rel, err)}
		}
		err = copyBundleEntry(output, archive, header.Name, header.Size, file.SHA256)
		if err == nil {
			if syncErr := output.Sync(); syncErr != nil {
				err = &localWriteError{fmt.Errorf("同步 %s: %w", rel, syncErr)}
			}
		}
		if closeErr := output.Close(); err == nil && closeErr != nil {
			err = &localWriteError{fmt.Errorf("关闭 %s: %w", rel, closeErr)}
		}
		if err != nil {
			return Extracted{}, err
		}
	}
	for name := range files {
		if !seen[name] {
			return Extracted{}, bundleInvalid("缺少清单列出的 %s", shownName(name))
		}
	}
	if !seen[bundleRegistriesName] {
		return Extracted{}, bundleInvalid("缺少 %s", bundleRegistriesName)
	}
	if !json.Valid(registries) {
		return Extracted{}, bundleInvalid("%s 不是合法的 JSON", bundleRegistriesName)
	}
	if verifyOnly {
		return Extracted{Manifest: manifest, Registries: registries}, nil
	}
	// 子目录先于上级目录同步，最后是解包目录本身
	synced := make([]string, 0, len(directories))
	for name := range directories {
		synced = append(synced, name)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(synced)))
	for _, name := range synced {
		if err := SyncDir(name); err != nil {
			return Extracted{}, &localWriteError{err}
		}
	}
	return Extracted{Manifest: manifest, Registries: registries}, nil
}

// makeParents 建好 destination 在解包目录里的上级目录（0700），已建过的记在 created 里
func makeParents(root, destination string, created map[string]bool) error {
	parent := filepath.Dir(destination)
	if created[parent] {
		return nil
	}
	if err := makeParents(root, parent, created); err != nil {
		return err
	}
	if err := os.Mkdir(parent, dirMode); err != nil && !errors.Is(err, fs.ErrExist) {
		return &localWriteError{fmt.Errorf("创建目录: %w", err)}
	}
	created[parent] = true
	return nil
}

// copyBundleEntry 从条目 name 读正好 size 字节写进 output，核对 sha256；读不够、读出错或校验和不符为账户包无效，写失败为本机写入错误
func copyBundleEntry(output io.Writer, input io.Reader, name string, size int64, want string) error {
	hasher := sha256.New()
	buffer := make([]byte, 32<<10)
	for remaining := size; remaining > 0; {
		chunk := buffer[:min(int64(len(buffer)), remaining)]
		count, readErr := input.Read(chunk)
		if count > 0 {
			hasher.Write(chunk[:count])
			if _, err := output.Write(chunk[:count]); err != nil {
				return &localWriteError{fmt.Errorf("写入: %w", err)}
			}
			remaining -= int64(count)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && remaining == 0 {
				break
			}
			return bundleInvalid("读取 %s 的内容: %v", shownName(name), readErr)
		}
	}
	if hex.EncodeToString(hasher.Sum(nil)) != want {
		return bundleInvalid("%s 的 sha256 与清单不符", shownName(name))
	}
	return nil
}

// validate 校验清单与期望、上限，返回按包内路径索引的账户文件
func (manifest Manifest) validate(expect Expect, limits Limits) (map[string]ManifestFile, error) {
	switch {
	case manifest.Format != BundleFormat:
		return nil, bundleInvalid("格式版本 %d 不是 %d", manifest.Format, BundleFormat)
	case !ProtoCompatible(manifest.ClusterProto):
		return nil, bundleInvalid("集群协议版本 %q 与本机 %s 不兼容", shownName(manifest.ClusterProto), ProtoVersion())
	case manifest.AccountID != expect.AccountID:
		return nil, bundleInvalid("账户 ID 与期望不符")
	case manifest.Epoch == 0 || manifest.Epoch != expect.Epoch:
		return nil, bundleInvalid("epoch %d 与期望的 %d 不符", manifest.Epoch, expect.Epoch)
	case !validSHA256(manifest.RegistriesSHA256):
		return nil, bundleInvalid("%s 的 sha256 写法不对", bundleRegistriesName)
	case manifest.RegistriesSize < 0 || manifest.RegistriesSize > limits.MaxRegistries:
		return nil, bundleInvalid("%s 超过 %d 字节", bundleRegistriesName, limits.MaxRegistries)
	case len(manifest.Files)+2 > limits.MaxEntries:
		return nil, bundleInvalid("条目超过 %d 个", limits.MaxEntries)
	}
	files := make(map[string]ManifestFile, len(manifest.Files))
	total := manifest.RegistriesSize
	for _, file := range manifest.Files {
		rel, ok := strings.CutPrefix(file.Name, bundleAccountPrefix)
		if !ok {
			return nil, bundleInvalid("清单里的 %q 不在 %s 下", shownName(file.Name), bundleAccountPrefix)
		}
		if err := validBundlePath(rel); err != nil {
			return nil, bundleInvalid("清单里的 %q: %v", shownName(file.Name), err)
		}
		if !allowedAccountFile(rel, manifest.WithCache) {
			return nil, bundleInvalid("清单里的 %q 不是允许的账户文件", shownName(file.Name))
		}
		if _, duplicate := files[file.Name]; duplicate {
			return nil, bundleInvalid("清单里的 %q 重复", shownName(file.Name))
		}
		if !validSHA256(file.SHA256) {
			return nil, bundleInvalid("清单里 %q 的 sha256 写法不对", shownName(file.Name))
		}
		if file.Size < 0 || file.Size > limits.MaxFile {
			return nil, bundleInvalid("%s 超过 %d 字节", shownName(file.Name), limits.MaxFile)
		}
		if total += file.Size; total > limits.MaxTotal {
			return nil, bundleInvalid("解开后超过 %d 字节", limits.MaxTotal)
		}
		files[file.Name] = file
	}
	for _, file := range bundleAccountFiles {
		if _, ok := files[bundleAccountPrefix+file.name]; file.required && !ok {
			return nil, bundleInvalid("清单里缺少 %s", file.name)
		}
	}
	if parent, name, conflict := shadowedParent(files); conflict {
		return nil, bundleInvalid("清单里的 %q 挡着 %q 的上级目录", shownName(parent), shownName(name))
	}
	return files, nil
}

// shadowedParent 找出清单里挡着另一个文件上级目录的文件（解包时建不出来）：把路径里的 / 换成比任何合法字符都小的 NUL 之后排序，某个文件
// 是别的文件的上级目录时，排在它紧后面的就是以它加 / 开头的路径，只比较相邻两项，O(n log n)，与路径深度无关（原先逐级比对、按深度平方增长）
func shadowedParent(files map[string]ManifestFile) (parent, name string, conflict bool) {
	keys := make([]string, 0, len(files))
	for name := range files {
		keys = append(keys, strings.ReplaceAll(name, "/", "\x00"))
	}
	sort.Strings(keys)
	for index := 1; index < len(keys); index++ {
		if previous := keys[index-1]; strings.HasPrefix(keys[index], previous+"\x00") {
			return strings.ReplaceAll(previous, "\x00", "/"), strings.ReplaceAll(keys[index], "\x00", "/"), true
		}
	}
	return "", "", false
}

// allowedAccountFile 判断包内的账户文件路径（account/ 之后的部分）在白名单里：顶层只认白名单的文件名，带缓存时另认 camoufox-cache/ 下的文件
func allowedAccountFile(rel string, withCache bool) bool {
	if !strings.Contains(rel, "/") {
		for _, file := range bundleAccountFiles {
			if rel == file.name {
				return true
			}
		}
		return false
	}
	return withCache && strings.HasPrefix(rel, bundleCacheDir+"/")
}

// validBundlePath 校验包内的相对路径：非空、不超过 1024 字节与 32 段、每段不超过 255 字节、不是绝对路径、没有反斜杠、NUL 与控制字符、
// 是合法 UTF-8、已经是规范形式（没有 .、..、空段与结尾的 /）
func validBundlePath(rel string) error {
	switch {
	case rel == "":
		return errors.New("路径为空")
	case len(rel) > maxBundlePathBytes:
		return fmt.Errorf("路径超过 %d 字节", maxBundlePathBytes)
	case strings.HasPrefix(rel, "/"):
		return errors.New("是绝对路径")
	case strings.Contains(rel, `\`):
		return errors.New("含反斜杠")
	case !utf8.ValidString(rel):
		return errors.New("不是合法的 UTF-8")
	case path.Clean(rel) != rel:
		return errors.New("不是规范路径")
	}
	segments := strings.Split(rel, "/")
	if len(segments) > maxBundlePathDepth {
		return fmt.Errorf("路径超过 %d 级", maxBundlePathDepth)
	}
	for _, segment := range segments {
		if segment == ".." || segment == "." {
			return errors.New("含 . 或 ..")
		}
		if len(segment) > maxBundleSegmentBytes {
			return fmt.Errorf("路径的一段超过 %d 字节", maxBundleSegmentBytes)
		}
	}
	for _, r := range rel {
		if r == 0 || unicode.IsControl(r) {
			return errors.New("含控制字符")
		}
	}
	return nil
}

// validSHA256 判断是 64 位小写十六进制
func validSHA256(sum string) bool {
	if len(sum) != sha256.Size*2 {
		return false
	}
	for index := 0; index < len(sum); index++ {
		if c := sum[index]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// FileSHA256 返回文件内容的 sha256（小写十六进制）与大小
func FileSHA256(filePath string) (sum string, size int64, err error) {
	defer func() { err = Pathless(err) }()
	file, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hasher := sha256.New()
	size, err = io.Copy(hasher, file)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), size, nil
}
