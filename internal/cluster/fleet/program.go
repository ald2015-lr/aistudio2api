package fleet

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"debug/buildinfo"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// 程序包（D24）里的文件名：程序在包里一律叫 aistudio2api（用 aistudio2api-node 代替时也是，D23）
const (
	bundleBinaryName  = "aistudio2api"
	bundleStartScript = "start.sh"
	bundleEnvExample  = ".env.example"
	bundleToolsDir    = "tools"
	// NodeBinaryName 为 glibc 退路用的静态编译程序的文件名（在主控的程序目录里，D23）
	NodeBinaryName = "aistudio2api-node"
)

// BundleCacheKeep 为程序包缓存里保留的个数（最近用过的）
const BundleCacheKeep = 3

// bundleToolPattern 为程序包收的 tools 下的文件名：只有 .sh 与 .py（与分发器 install-bundle 的白名单同一条规则，附录 A）
var bundleToolPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.(sh|py)$`)

// bundleCachePattern 为缓存里的程序包文件名：<sha256>.tar.gz
var bundleCachePattern = regexp.MustCompile(`^[0-9a-f]{64}\.tar\.gz$`)

// bundleTempPattern 为生成中的程序包的临时文件名（CreateTemp 的 .build-*.tmp）
var bundleTempPattern = regexp.MustCompile(`^\.build-[0-9]+\.tmp$`)

// staleBundleTemp 为留在缓存目录里的临时文件（生成到一半主控被强杀）多久之后删掉
const staleBundleTemp = time.Hour

// errNoStartScript 为程序目录里没有 start.sh（主控不是从 ./start.sh build 编出的程序目录运行的）
var errNoStartScript = errors.New("程序目录里没有 start.sh，主控要从 ./start.sh build 编出的程序目录运行才能装机")

// bundleMu 让同一进程里的 BuildBundle 依次进行（几台节点同时装机时不同时写、同时清理缓存目录）
var bundleMu sync.Mutex

// BundleSource 为程序包的来源：Dir 为程序目录（start.sh、.env.example、tools/ 从这里取），Binary 为装到节点上的程序
// （正在运行的程序，或 D23 的 aistudio2api-node）
type BundleSource struct {
	Dir, Binary string
}

// Bundle 为生成（或从缓存复用）的程序包
type Bundle struct {
	// Path 为缓存里的程序包（<缓存目录>/<sha256>.tar.gz，0600）
	Path string
	// SHA256 为程序包的 sha256（install-bundle 的参数）
	SHA256 string
	// BinarySHA256 为包里程序的 sha256（记进节点记录，与节点状态里的版本比较，D17）。不要原样写进步骤输出：整段的 64 位十六进制
	// 会被打码器换成 [已打码]（§0.9）；D23 要打印的那一行用 BinaryOutputLine
	BinarySHA256 string
	// Size 为程序包的字节数
	Size int64
}

// BinaryOutputLine 返回 bundle 步骤输出里打印装到节点上的程序的 sha256 的那一行（D23，不论装的是正在运行的程序还是
// aistudio2api-node）：“装到节点上的程序 sha256 <四段>”。sha256 分四段、每段 16 位写，经 Runner 两次打码后仍留在输出里；
// 四段连起来即节点上 sha256sum aistudio2api 的结果
func (b Bundle) BinaryOutputLine() string {
	return "装到节点上的程序 sha256 " + groupHex(b.BinarySHA256)
}

// BundleOptions 为生成程序包的选项
type BundleOptions struct {
	// GzipLevel 为 gzip 的压缩级别：生产用 gzip.DefaultCompression；测试用 gzip.NoCompression（零值，同样是确定的字节，D24）
	GzipLevel int
}

// buildRevision 为程序的构建信息里的版本（debug/buildinfo）
type buildRevision struct {
	// Revision 为 vcs.revision（读不出时为空）
	Revision string
	// Modified 为 vcs.modified 是 true，或者没有这一项（无从确认是从没有改动的代码编译的）
	Modified bool
}

// readBuildRevision 读程序的构建信息里的 vcs.revision 与 vcs.modified
func readBuildRevision(path string) (buildRevision, error) {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return buildRevision{}, cluster.Pathless(err)
	}
	revision := buildRevision{Modified: true}
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision.Revision = setting.Value
		case "vcs.modified":
			revision.Modified = setting.Value != "false"
		}
	}
	return revision, nil
}

// DefaultBundleSource 返回生产用的程序包来源：os.Executable 经 EvalSymlinks 之后所在的目录（从不用工作目录）。目录里有
// aistudio2api-node 时按 D23 判断能不能用它代替正在运行的程序：要是静态编译的（不需要任何 GLIBC_ 版本、也不依赖共享库，
// CGO_ENABLED=0 加 -buildmode=pie 编出的也算）、构建信息里的 vcs.revision 与正在运行的程序相同且 vcs.modified=false；用它时
// notes 里写明并带上它的 sha256，不用时 notes 里写明原因（构建信息只是数据、不是完整性校验：程序目录里的 aistudio2api-node
// 与正在运行的程序同等受信任）。目录里没有 start.sh 时报错
func DefaultBundleSource() (BundleSource, []string, error) {
	executable, err := os.Executable()
	if err != nil {
		return BundleSource{}, nil, fmt.Errorf("找不到正在运行的程序: %w", cluster.Pathless(err))
	}
	return bundleSourceFor(executable, readBuildRevision)
}

// bundleSourceFor 为 DefaultBundleSource 的实现：executable 为正在运行的程序，revisionOf 读构建信息（测试注入）
func bundleSourceFor(executable string, revisionOf func(string) (buildRevision, error)) (source BundleSource, notes []string, err error) {
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return BundleSource{}, nil, fmt.Errorf("找不到正在运行的程序: %w", cluster.Pathless(err))
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return BundleSource{}, nil, fmt.Errorf("找不到正在运行的程序: %w", cluster.Pathless(err))
	}
	dir := filepath.Dir(resolved)
	if !regularFile(filepath.Join(dir, bundleStartScript)) {
		return BundleSource{}, nil, errNoStartScript
	}
	source = BundleSource{Dir: dir, Binary: resolved}
	alternative := filepath.Join(dir, NodeBinaryName)
	if _, err := os.Lstat(alternative); errors.Is(err, fs.ErrNotExist) {
		return source, nil, nil
	}
	note, use := judgeNodeBinary(resolved, alternative, revisionOf)
	if use {
		source.Binary = alternative
	}
	return source, []string{note}, nil
}

// judgeNodeBinary 按 D23 判断能不能用 alternative（aistudio2api-node）代替正在运行的程序 running，返回写进步骤输出的说明
func judgeNodeBinary(running, alternative string, revisionOf func(string) (buildRevision, error)) (note string, use bool) {
	const ignored = "，不用它（仍装正在运行的程序）"
	if !regularFile(alternative) {
		return "程序目录里的 " + NodeBinaryName + " 不是普通文件" + ignored, false
	}
	glibc, static, err := RequiredGLIBC(alternative)
	if err == nil && !static && glibc == "" {
		// D23 的“静态”是不需要任何 GLIBC_ 版本：CGO_ENABLED=0 加 -buildmode=pie（例如 GOFLAGS 里带着）编出的程序有 .dynamic 节，
		// 但不依赖任何共享库，哪个节点都能跑。还依赖共享库的（musl 动态链接之类）不算
		static, err = noSharedLibraries(alternative)
	}
	if err != nil {
		return "读不出 " + NodeBinaryName + " 的格式（" + err.Error() + "）" + ignored, false
	}
	if !static {
		need := ""
		if glibc != "" {
			need = "（需要 GLIBC_" + glibc + "）"
		}
		return NodeBinaryName + " 不是静态编译的" + need + ignored +
			"；请在主控程序目录执行 CGO_ENABLED=0 go build -trimpath -o " + NodeBinaryName + " ./cmd/aistudio2api", false
	}
	runningRevision, err := revisionOf(running)
	if err != nil || runningRevision.Revision == "" {
		return "读不出正在运行的程序的版本（vcs.revision），无法确认 " + NodeBinaryName + " 与它相同" + ignored, false
	}
	nodeRevision, err := revisionOf(alternative)
	if err != nil || nodeRevision.Revision == "" {
		return "读不出 " + NodeBinaryName + " 的版本（vcs.revision）" + ignored, false
	}
	if nodeRevision.Revision != runningRevision.Revision {
		return NodeBinaryName + " 的版本（" + shortRevision(nodeRevision.Revision) + "）与正在运行的程序（" +
			shortRevision(runningRevision.Revision) + "）不同" + ignored + "；请在主控程序目录重新编译", false
	}
	if nodeRevision.Modified {
		return NodeBinaryName + " 是从有未提交改动的代码编译的（vcs.modified 不是 false）" + ignored, false
	}
	sum, err := fileSHA256(alternative)
	if err != nil {
		return "读不出 " + NodeBinaryName + "（" + err.Error() + "）" + ignored, false
	}
	return "改用程序目录里静态编译的 " + NodeBinaryName + "（与正在运行的程序同一版本 " + shortRevision(runningRevision.Revision) +
		"；sha256 " + groupHex(sum) + "）", true
}

// noSharedLibraries 报告 ELF 程序是不是不依赖任何共享库（没有 DT_NEEDED）。错误不带绝对路径
func noSharedLibraries(path string) (bool, error) {
	file, err := elf.Open(path)
	if err != nil {
		return false, fmt.Errorf("读取程序的 ELF 格式: %w", cluster.Pathless(err))
	}
	defer file.Close()
	libraries, err := file.ImportedLibraries()
	if err != nil {
		return false, fmt.Errorf("读取程序依赖的共享库: %w", cluster.Pathless(err))
	}
	return len(libraries) == 0, nil
}

// shortRevision 返回版本的前 12 位（日志与说明里用）
func shortRevision(revision string) string {
	if len(revision) > 12 {
		return revision[:12]
	}
	return revision
}

// groupHex 把 64 位十六进制的 sha256 写成四段、每段 16 位（空格分开）：步骤输出要经打码器，整段的 64 位十六进制会被当成令牌
// 打码（§0.9 第 6 项），分段写才能留在输出里给人核对（四段连起来即 sha256sum 的结果）
func groupHex(sum string) string {
	var parts []string
	for len(sum) > 16 {
		parts = append(parts, sum[:16])
		sum = sum[16:]
	}
	return strings.Join(append(parts, sum), " ")
}

// regularFile 报告 path 本身（不跟随符号链接）是不是普通文件：程序目录里的 start.sh、.env.example、tools 下的文件与
// aistudio2api-node 是符号链接时不收（免得把链接指向的、程序目录之外的文件装到节点上）
func regularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// fileSHA256 返回文件内容的 sha256（小写十六进制）
func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", cluster.Pathless(err)
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", cluster.Pathless(err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// bundleFile 为程序包里的一个条目
type bundleFile struct {
	// name 为包里的名字（目录以 / 结尾）
	name string
	// source 为文件的来源（目录为空）
	source string
	mode   int64
}

// bundleFiles 列出程序包的条目（按名字排序）：程序（aistudio2api，0755；跟随符号链接）、start.sh（0755）、.env.example（0644，
// 没有时不带）、tools/（0755，没有这个目录时不带）与其中的 *.sh（0755）、*.py（0644）。除程序外只收普通文件本身（符号链接不收）；
// tools 下别的文件与子目录都不收
func bundleFiles(source BundleSource) ([]bundleFile, error) {
	if info, err := os.Stat(source.Binary); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("找不到要装到节点上的程序")
	}
	startScript := filepath.Join(source.Dir, bundleStartScript)
	if !regularFile(startScript) {
		return nil, errNoStartScript
	}
	files := []bundleFile{
		{name: bundleBinaryName, source: source.Binary, mode: 0o755},
		{name: bundleStartScript, source: startScript, mode: 0o755},
	}
	if envExample := filepath.Join(source.Dir, bundleEnvExample); regularFile(envExample) {
		files = append(files, bundleFile{name: bundleEnvExample, source: envExample, mode: 0o644})
	}
	tools := filepath.Join(source.Dir, bundleToolsDir)
	if info, err := os.Lstat(tools); err == nil && info.IsDir() {
		entries, err := os.ReadDir(tools)
		if err != nil {
			return nil, fmt.Errorf("读取 tools 目录: %w", err)
		}
		files = append(files, bundleFile{name: bundleToolsDir + "/", mode: 0o755})
		for _, entry := range entries {
			name := entry.Name()
			path := filepath.Join(tools, name)
			if !bundleToolPattern.MatchString(name) || !regularFile(path) {
				continue
			}
			mode := int64(0o644)
			if strings.HasSuffix(name, ".sh") {
				mode = 0o755
			}
			files = append(files, bundleFile{name: bundleToolsDir + "/" + name, source: path, mode: mode})
		}
	}
	sort.Slice(files, func(left, right int) bool { return files[left].name < files[right].name })
	return files, nil
}

// BuildBundle 按 D24 生成程序包（tar.gz）放进缓存目录 cacheDir（0700）：条目见 bundleFiles，按名字排序，属主与属组为 0（不写
// 用户名），权限 0755（程序、*.sh 与目录）或 0644，修改时间一律为程序的修改时间（精确到秒），gzip 头不带文件名与时间。同样的
// 输入得到同样的字节，所以程序没变时 sha256 相同，复用缓存里已有的 <sha256>.tar.gz（内容核对一致才复用）。用到的程序包的
// 修改时间改为 now()；缓存只留修改时间最新的 BundleCacheKeep 个，留下的生成到一半的临时文件超过一小时的删掉。错误不带绝对路径
func BuildBundle(source BundleSource, cacheDir string, options BundleOptions, now func() time.Time) (bundle Bundle, err error) {
	defer func() { err = cluster.Pathless(err, cacheDir, source.Dir) }()
	if now == nil {
		now = time.Now
	}
	bundleMu.Lock()
	defer bundleMu.Unlock()
	files, err := bundleFiles(source)
	if err != nil {
		return Bundle{}, err
	}
	if _, err := cluster.EnsureDir(cacheDir); err != nil {
		return Bundle{}, fmt.Errorf("程序包缓存目录: %w", err)
	}
	temporary, err := os.CreateTemp(cacheDir, ".build-*.tmp")
	if err != nil {
		return Bundle{}, fmt.Errorf("创建临时文件: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	hash := sha256.New()
	counter := &countingWriter{}
	binarySum, err := writeBundle(io.MultiWriter(temporary, hash, counter), files, options.GzipLevel)
	if err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return Bundle{}, fmt.Errorf("生成程序包: %w", err)
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	final := filepath.Join(cacheDir, sum+".tar.gz")
	if cached, _ := fileSHA256IfRegular(final); cached != sum {
		if err := os.Chmod(temporaryName, 0o600); err != nil {
			return Bundle{}, fmt.Errorf("设置程序包的权限: %w", err)
		}
		if err := os.Rename(temporaryName, final); err != nil {
			return Bundle{}, fmt.Errorf("保存程序包: %w", err)
		}
		if err := cluster.SyncDir(cacheDir); err != nil {
			return Bundle{}, fmt.Errorf("保存程序包: %w", err)
		}
	}
	used := now()
	if err := os.Chtimes(final, used, used); err != nil {
		return Bundle{}, fmt.Errorf("记录程序包的使用时间: %w", err)
	}
	if err := pruneBundleCache(cacheDir, final, used); err != nil {
		return Bundle{}, err
	}
	return Bundle{Path: final, SHA256: sum, BinarySHA256: binarySum, Size: counter.n}, nil
}

// writeBundle 把 files 写成 tar.gz 写进 w，返回程序（第一个来源是 aistudio2api 的条目）的 sha256
func writeBundle(w io.Writer, files []bundleFile, level int) (binarySum string, err error) {
	zipper, err := gzip.NewWriterLevel(w, level)
	if err != nil {
		return "", err
	}
	archive := tar.NewWriter(zipper)
	var modTime time.Time
	for _, file := range files {
		if file.name == bundleBinaryName {
			info, err := os.Stat(file.source)
			if err != nil {
				return "", err
			}
			modTime = info.ModTime().Truncate(time.Second)
		}
	}
	for _, file := range files {
		if file.source == "" {
			header := &tar.Header{Name: file.name, Typeflag: tar.TypeDir, Mode: file.mode, ModTime: modTime}
			if err := archive.WriteHeader(header); err != nil {
				return "", err
			}
			continue
		}
		sum, err := writeBundleFile(archive, file, modTime)
		if err != nil {
			return "", err
		}
		if file.name == bundleBinaryName {
			binarySum = sum
		}
	}
	if err := archive.Close(); err != nil {
		return "", err
	}
	if err := zipper.Close(); err != nil {
		return "", err
	}
	return binarySum, nil
}

// writeBundleFile 把一个普通文件写进 archive（大小取打开之后的 Stat：写的过程中文件被改了时 tar 报错），返回内容的 sha256
func writeBundleFile(archive *tar.Writer, file bundleFile, modTime time.Time) (string, error) {
	opened, err := os.Open(file.source)
	if err != nil {
		return "", err
	}
	defer opened.Close()
	info, err := opened.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s 不是普通文件", file.name)
	}
	header := &tar.Header{Name: file.name, Typeflag: tar.TypeReg, Mode: file.mode, Size: info.Size(), ModTime: modTime}
	if err := archive.WriteHeader(header); err != nil {
		return "", err
	}
	hash := sha256.New()
	written, err := io.Copy(archive, io.TeeReader(opened, hash))
	if err != nil {
		return "", err
	}
	if written != info.Size() {
		return "", fmt.Errorf("%s 在打包时变了", file.name)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// fileSHA256IfRegular 返回 path 是普通文件（不跟随符号链接）时内容的 sha256，否则为空串
func fileSHA256IfRegular(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", err
	}
	return fileSHA256(path)
}

// pruneBundleCache 缓存只留修改时间最新的 BundleCacheKeep 个程序包（current 是刚用到的，总是留下），删掉超过一小时的临时文件
func pruneBundleCache(cacheDir, current string, now time.Time) error {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return fmt.Errorf("读取程序包缓存目录: %w", err)
	}
	type cached struct {
		path    string
		modTime time.Time
	}
	var bundles []cached
	for _, entry := range entries {
		path := filepath.Join(cacheDir, entry.Name())
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		switch {
		case bundleCachePattern.MatchString(entry.Name()):
			if path != current {
				bundles = append(bundles, cached{path: path, modTime: info.ModTime()})
			}
		case bundleTempPattern.MatchString(entry.Name()) && now.Sub(info.ModTime()) > staleBundleTemp:
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("删除留下的临时文件: %w", err)
			}
		}
	}
	sort.Slice(bundles, func(left, right int) bool {
		if !bundles[left].modTime.Equal(bundles[right].modTime) {
			return bundles[left].modTime.After(bundles[right].modTime)
		}
		return bundles[left].path < bundles[right].path
	})
	for index, bundle := range bundles {
		if index < BundleCacheKeep-1 {
			continue
		}
		if err := os.Remove(bundle.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("删除旧的程序包: %w", err)
		}
	}
	return nil
}

// countingWriter 记下写过的字节数
type countingWriter struct{ n int64 }

func (w *countingWriter) Write(data []byte) (int, error) {
	w.n += int64(len(data))
	return len(data), nil
}
