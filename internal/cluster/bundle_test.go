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
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	bundleTestAccount = "a@example.com"
	// bundleTestCookie 为认证文件里的哨兵值：任何错误文案都不能带出它
	bundleTestCookie = "SENTINEL-COOKIE-VALUE"
)

var (
	bundleTestRegistries = []byte(`{"version":1,"permission_denied":{"identity":"x","models":{}}}`)
	bundleTestNow        = time.Date(2026, 12, 7, 8, 9, 10, 0, time.UTC)
)

// writeBundleAccount 建一个账户目录：白名单里的账户文件、浏览器缓存（锁文件、创建标记与子目录）与不进账户包的杂项
func writeBundleAccount(t *testing.T, root string) string {
	t.Helper()
	directory := filepath.Join(root, "auth", bundleTestAccount)
	writeTestFile(t, filepath.Join(directory, "account.json"), `{"label":"a@example.com","enabled":true,"proxy":""}`, 0o644)
	writeTestFile(t, filepath.Join(directory, "storage-state.json"), `{"cookies":[{"name":"SAPISID","value":"`+bundleTestCookie+`"}]}`, 0o600)
	writeTestFile(t, filepath.Join(directory, "camoufox-fingerprint.json"), `{"screen":1}`, 0o600)
	writeTestFile(t, filepath.Join(directory, "runtime-state.json"), `{"cooldowns":{}}`, 0o600)
	writeTestFile(t, filepath.Join(directory, "studio-key.json"), `{"key":"x"}`, 0o600)
	writeTestFile(t, filepath.Join(directory, "camoufox-cache", ".lock"), "", 0o600)
	writeTestFile(t, filepath.Join(directory, "camoufox-cache", ".created"), "2026-12-01T00:00:00Z", 0o600)
	writeTestFile(t, filepath.Join(directory, "camoufox-cache", "cache2", "entries", "ABC123"), "cached", 0o600)
	writeTestFile(t, filepath.Join(directory, "notes.txt"), "not exported", 0o600)
	return directory
}

// exportTestBundle 导出测试账户的包，返回包信息与账户目录
func exportTestBundle(t *testing.T, root string, withCache bool) (BundleInfo, string) {
	t.Helper()
	directory := writeBundleAccount(t, root)
	detached := filepath.Join(root, "runtime", "cluster", "detached", bundleTestAccount+".8")
	if _, err := EnsureDir(detached); err != nil {
		t.Fatal(err)
	}
	info, err := WriteBundle(filepath.Join(detached, "bundle.tar.gz"), ExportSpec{
		AccountID: bundleTestAccount, SourceNode: "local", Epoch: 8, AccountDir: directory,
		Registries: bundleTestRegistries, WithCache: withCache, Now: bundleTestNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	return info, directory
}

// incomingParent 建好解包的上级目录（auth/.incoming）
func incomingParent(t *testing.T, root string) string {
	t.Helper()
	parent := filepath.Join(root, "auth", ".incoming")
	if _, err := EnsureDir(parent); err != nil {
		t.Fatal(err)
	}
	return parent
}

// TestBundleRoundTrip 导出再解开：账户文件逐字节相同、0600（目录 0700），registries 原样，清单与写出时相同；不带缓存时缓存与白名单外的
// 文件都不进包；包本身 0600、sha256 与大小与文件一致
func TestBundleRoundTrip(t *testing.T) {
	root := t.TempDir()
	info, directory := exportTestBundle(t, root, false)
	assertPerm(t, info.Path, 0o600)
	sum, size, err := FileSHA256(info.Path)
	if err != nil || sum != info.SHA256 || size != info.Size {
		t.Fatalf("包的 sha256 与大小：%s %d，记下 %s %d（%v）", sum, size, info.SHA256, info.Size, err)
	}
	manifest := info.Manifest
	if manifest.Format != BundleFormat || manifest.ClusterProto != "1.0" || manifest.AccountID != bundleTestAccount || manifest.Epoch != 8 ||
		manifest.SourceNode != "local" || !manifest.ExportedAt.Equal(bundleTestNow) || manifest.WithCache {
		t.Fatalf("清单：%+v", manifest)
	}
	var names []string
	for _, file := range manifest.Files {
		names = append(names, file.Name)
	}
	want := []string{
		"account/account.json", "account/camoufox-fingerprint.json", "account/runtime-state.json", "account/storage-state.json", "account/studio-key.json",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("清单里的文件：%v", names)
	}
	if manifest.Files[0].Mode != 0o644 && runtime.GOOS != "windows" {
		t.Fatalf("清单记下原来的权限：%o", manifest.Files[0].Mode)
	}

	parent := incomingParent(t, root)
	extracted, err := ExtractBundle(info.Path, Expect{AccountID: bundleTestAccount, Epoch: 8, SHA256: info.SHA256}, parent, DefaultLimits(false))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(extracted.Dir) != parent || !strings.HasPrefix(filepath.Base(extracted.Dir), ".tmp-"+bundleTestAccount+"-") {
		t.Fatalf("解包目录：%s", extracted.Dir)
	}
	assertPerm(t, extracted.Dir, 0o700)
	if !bytes.Equal(extracted.Registries, bundleTestRegistries) {
		t.Fatalf("registries：%s", extracted.Registries)
	}
	gotManifest, _ := json.Marshal(extracted.Manifest)
	wantManifest, _ := json.Marshal(manifest)
	if !bytes.Equal(gotManifest, wantManifest) {
		t.Fatalf("解出的清单与写出的不同：\n%s\n%s", gotManifest, wantManifest)
	}
	for _, name := range []string{"account.json", "storage-state.json", "camoufox-fingerprint.json", "runtime-state.json", "studio-key.json"} {
		original, err := os.ReadFile(filepath.Join(directory, name))
		if err != nil {
			t.Fatal(err)
		}
		copied, err := os.ReadFile(filepath.Join(extracted.Dir, name))
		if err != nil || !bytes.Equal(original, copied) {
			t.Fatalf("%s 与原文件不同：%v", name, err)
		}
		assertPerm(t, filepath.Join(extracted.Dir, name), 0o600)
	}
	if got := listNames(t, extracted.Dir); !slices.Equal(got, []string{
		"account.json", "camoufox-fingerprint.json", "runtime-state.json", "storage-state.json", "studio-key.json",
	}) {
		t.Fatalf("不带缓存时解出的文件：%v", got)
	}
}

// TestBundleWithCache 带缓存时 camoufox-cache 下的普通文件进包（锁文件与符号链接不进），子目录解开为 0700；不带缓存时同一个目录不进包
func TestBundleWithCache(t *testing.T) {
	root := t.TempDir()
	directory := writeBundleAccount(t, root)
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(directory, "storage-state.json"), filepath.Join(directory, "camoufox-cache", "link")); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(root, "bundle.tar.gz")
	info, err := WriteBundle(target, ExportSpec{
		AccountID: bundleTestAccount, SourceNode: "n1", Epoch: 3, AccountDir: directory, Registries: bundleTestRegistries, WithCache: true, Now: bundleTestNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var cache []string
	for _, file := range info.Manifest.Files {
		if strings.HasPrefix(file.Name, "account/camoufox-cache/") {
			cache = append(cache, file.Name)
		}
	}
	if !slices.Equal(cache, []string{"account/camoufox-cache/.created", "account/camoufox-cache/cache2/entries/ABC123"}) {
		t.Fatalf("缓存文件：%v", cache)
	}
	parent := incomingParent(t, root)
	extracted, err := ExtractBundle(target, Expect{AccountID: bundleTestAccount, Epoch: 3}, parent, DefaultLimits(true))
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(extracted.Dir, "camoufox-cache", "cache2", "entries", "ABC123")); err != nil || string(data) != "cached" {
		t.Fatalf("缓存文件内容：%q %v", data, err)
	}
	for _, name := range []string{"camoufox-cache", "camoufox-cache/cache2", "camoufox-cache/cache2/entries"} {
		assertPerm(t, filepath.Join(extracted.Dir, filepath.FromSlash(name)), 0o700)
	}
	for _, name := range []string{"camoufox-cache/.lock", "camoufox-cache/link", "notes.txt"} {
		if _, err := os.Lstat(filepath.Join(extracted.Dir, filepath.FromSlash(name))); err == nil {
			t.Fatalf("%s 不应进包", name)
		}
	}
}

// TestBundleEntries 包里只有普通文件条目：清单在最前、registries.json 在最后，账户文件按名称排序，条目头 0600、不带用户名与组名
func TestBundleEntries(t *testing.T) {
	info, _ := exportTestBundle(t, t.TempDir(), false)
	entries := readRawBundle(t, info.Path)
	var names []string
	for _, entry := range entries {
		header := entry.header
		if header.Typeflag != tar.TypeReg || header.Mode != 0o600 || header.Uname != "" || header.Gname != "" || header.Uid != 0 || header.Gid != 0 {
			t.Fatalf("条目头 %s：%+v", header.Name, header)
		}
		names = append(names, header.Name)
	}
	want := []string{
		"manifest.json", "account/account.json", "account/camoufox-fingerprint.json", "account/runtime-state.json",
		"account/storage-state.json", "account/studio-key.json", "registries.json",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("条目：%v", names)
	}
	if bytes.Contains(entries[0].body, []byte(bundleTestCookie)) {
		t.Fatal("清单里不应有认证文件的内容")
	}
}

// TestWriteBundleErrors 缺必需文件、白名单里的文件是符号链接、epoch 为 0、账户 ID 不合规、登记表不是 JSON、目标目录不存在都报错，
// 不留下文件；同一路径重写时原子替换
func TestWriteBundleErrors(t *testing.T) {
	root := t.TempDir()
	directory := writeBundleAccount(t, root)
	target := filepath.Join(root, "bundle.tar.gz")
	spec := ExportSpec{AccountID: bundleTestAccount, Epoch: 1, AccountDir: directory, Registries: bundleTestRegistries, Now: bundleTestNow}
	for name, mutate := range map[string]func(*ExportSpec){
		"epoch 为 0":  func(spec *ExportSpec) { spec.Epoch = 0 },
		"账户 ID 不合规":  func(spec *ExportSpec) { spec.AccountID = "../x" },
		"登记表不是 JSON": func(spec *ExportSpec) { spec.Registries = []byte("{") },
		"账户目录不存在":    func(spec *ExportSpec) { spec.AccountDir = filepath.Join(root, "missing") },
		"目标目录不存在":    func(spec *ExportSpec) {},
	} {
		attempt := spec
		mutate(&attempt)
		path := target
		if name == "目标目录不存在" {
			path = filepath.Join(root, "missing-dir", "bundle.tar.gz")
		}
		if _, err := WriteBundle(path, attempt); err == nil {
			t.Fatalf("%s：应报错", name)
		}
	}
	if _, err := os.Lstat(target); err == nil {
		t.Fatal("失败时不应留下包")
	}
	first, err := WriteBundle(target, spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Now = spec.Now.Add(time.Hour)
	second, err := WriteBundle(target, spec)
	if err != nil || second.SHA256 == first.SHA256 {
		t.Fatalf("重写：%v（sha256 应随导出时间变化）", err)
	}
	if names := listNames(t, root); !slices.Equal(names, []string{"auth", "bundle.tar.gz"}) {
		t.Fatalf("不应留下临时文件：%v", names)
	}
	if runtime.GOOS != "windows" {
		state := filepath.Join(directory, "storage-state.json")
		moved := filepath.Join(root, "state-elsewhere.json")
		if err := os.Rename(state, moved); err != nil {
			t.Fatal(err)
		}
		if _, err := WriteBundle(target, spec); err == nil || !strings.Contains(err.Error(), "storage-state.json") {
			t.Fatalf("缺必需文件：%v", err)
		}
		if err := os.Symlink(moved, state); err != nil {
			t.Fatal(err)
		}
		if _, err := WriteBundle(target, spec); err == nil || !strings.Contains(err.Error(), "不是普通文件") {
			t.Fatalf("符号链接：%v", err)
		}
	}
}

// TestWriteBundleChangedDuringExport 算完清单之后、打包之前账户文件被改动（变了内容或变短）：报错、不写出与清单不符的包
func TestWriteBundleChangedDuringExport(t *testing.T) {
	for name, change := range map[string]string{"内容变了": `{"label":"b@example.com","enabled":true,"proxy":""}`, "变短了": `{}`} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			directory := writeBundleAccount(t, root)
			bundleHashedHook = func() { writeTestFile(t, filepath.Join(directory, "account.json"), change, 0o600) }
			t.Cleanup(func() { bundleHashedHook = nil })
			target := filepath.Join(root, "bundle.tar.gz")
			_, err := WriteBundle(target, ExportSpec{
				AccountID: bundleTestAccount, Epoch: 1, AccountDir: directory, Registries: bundleTestRegistries, Now: bundleTestNow,
			})
			if err == nil || !strings.Contains(err.Error(), "在打包时被改动") {
				t.Fatalf("应报打包时被改动：%v", err)
			}
			if names := listNames(t, root); !slices.Equal(names, []string{"auth"}) {
				t.Fatalf("不应留下包或临时文件：%v", names)
			}
		})
	}
}

// rawEntry 为账户包里的一个条目（条目头与内容），供测试改写
type rawEntry struct {
	header tar.Header
	body   []byte
}

// readRawBundle 读出账户包的全部条目
func readRawBundle(t *testing.T, path string) []rawEntry {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	archive := tar.NewReader(compressed)
	var entries []rawEntry
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(archive)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, rawEntry{header: *header, body: body})
	}
}

// writeRawBundle 把条目写成账户包（条目头的 Size 按内容重算，普通文件以外的条目不带内容）
func writeRawBundle(t *testing.T, path string, entries []rawEntry) {
	t.Helper()
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(compressed)
	for _, entry := range entries {
		header := entry.header
		header.Size = int64(len(entry.body))
		if header.Typeflag != tar.TypeReg {
			header.Size = 0
		}
		if err := archive.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if header.Typeflag == tar.TypeReg {
			if _, err := archive.Write(entry.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buffer.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// cloneEntries 深拷贝条目
func cloneEntries(entries []rawEntry) []rawEntry {
	cloned := make([]rawEntry, len(entries))
	for index, entry := range entries {
		cloned[index] = rawEntry{header: entry.header, body: slices.Clone(entry.body)}
	}
	return cloned
}

// entryIndex 返回条目的下标（没有时测试失败）
func entryIndex(t *testing.T, entries []rawEntry, name string) int {
	t.Helper()
	for index, entry := range entries {
		if entry.header.Name == name {
			return index
		}
	}
	t.Fatalf("没有条目 %s", name)
	return -1
}

// editManifest 改写清单条目
func editManifest(t *testing.T, entries []rawEntry, edit func(*Manifest)) []rawEntry {
	t.Helper()
	index := entryIndex(t, entries, bundleManifestName)
	var manifest Manifest
	if err := json.Unmarshal(entries[index].body, &manifest); err != nil {
		t.Fatal(err)
	}
	edit(&manifest)
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	entries[index].body = data
	return entries
}

// regularEntry 返回一个普通文件条目
func regularEntry(name string, body []byte) rawEntry {
	return rawEntry{header: tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o600, ModTime: bundleTestNow}, body: body}
}

// sumOf 返回内容的 sha256
func sumOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// addListedFile 在清单与条目里都加一个文件（插在 registries.json 之前）
func addListedFile(t *testing.T, entries []rawEntry, name string, body []byte, withCache bool) []rawEntry {
	t.Helper()
	entries = editManifest(t, entries, func(manifest *Manifest) {
		manifest.WithCache = manifest.WithCache || withCache
		manifest.Files = append(manifest.Files, ManifestFile{Name: name, SHA256: sumOf(body), Size: int64(len(body)), Mode: 0o600})
	})
	last := len(entries) - 1
	return slices.Insert(entries, last, regularEntry(name, body))
}

// TestExtractBundleRejects 篡改、路径穿越、特殊条目、缺项、重复、超限与期望不符的账户包全部按 ErrBundleInvalid 拒绝，不留半个目录，
// 错误文案不带认证文件的内容
func TestExtractBundleRejects(t *testing.T) {
	root := t.TempDir()
	info, _ := exportTestBundle(t, root, false)
	original := readRawBundle(t, info.Path)
	parent := incomingParent(t, root)
	// reason 为错误文案里应有的片段：确认是按这个原因拒绝的，不是碰巧被别的检查拦下
	type rejectCase struct {
		name   string
		reason string
		mutate func(t *testing.T, entries []rawEntry) []rawEntry
		expect func(expect *Expect)
		limits func(limits *Limits)
	}
	replaceBody := func(name string, body func([]byte) []byte) func(t *testing.T, entries []rawEntry) []rawEntry {
		return func(t *testing.T, entries []rawEntry) []rawEntry {
			index := entryIndex(t, entries, name)
			entries[index].body = body(entries[index].body)
			return entries
		}
	}
	retype := func(name string, typeflag byte, linkname string) func(t *testing.T, entries []rawEntry) []rawEntry {
		return func(t *testing.T, entries []rawEntry) []rawEntry {
			index := entryIndex(t, entries, name)
			entries[index].header.Typeflag, entries[index].header.Linkname = typeflag, linkname
			entries[index].header.Devmajor, entries[index].header.Devminor = 1, 3
			entries[index].body = nil
			return entries
		}
	}
	manifestEdit := func(edit func(*Manifest)) func(t *testing.T, entries []rawEntry) []rawEntry {
		return func(t *testing.T, entries []rawEntry) []rawEntry { return editManifest(t, entries, edit) }
	}
	cases := []rejectCase{
		{name: "文件内容被改", reason: "account/account.json 的 sha256 与清单不符", mutate: replaceBody("account/account.json", func(body []byte) []byte {
			return bytes.Replace(body, []byte("true"), []byte("fals"), 1)
		})},
		{name: "文件比清单长", reason: "account/account.json 的大小与清单不符", mutate: replaceBody("account/account.json", func(body []byte) []byte { return append(body, ' ') })},
		{name: "registries 被改", reason: "registries.json 的 sha256 与清单不符", mutate: replaceBody(bundleRegistriesName, func(body []byte) []byte {
			return bytes.Replace(body, []byte(`"x"`), []byte(`"y"`), 1)
		})},
		{name: "清单的 sha256 被改", reason: "account/account.json 的 sha256 与清单不符", mutate: manifestEdit(func(manifest *Manifest) { manifest.Files[0].SHA256 = sumOf([]byte("other")) })},
		{name: "清单的 sha256 写法不对", reason: "sha256 写法不对", mutate: manifestEdit(func(manifest *Manifest) { manifest.Files[0].SHA256 = "XYZ" })},
		{name: "账户 ID 与期望不符", reason: "账户 ID 与期望不符", mutate: manifestEdit(func(manifest *Manifest) { manifest.AccountID = "b@example.com" })},
		{name: "epoch 与期望不符", reason: "epoch 7 与期望的 8 不符", mutate: manifestEdit(func(manifest *Manifest) { manifest.Epoch = 7 })},
		{name: "格式版本不对", reason: "格式版本 2", mutate: manifestEdit(func(manifest *Manifest) { manifest.Format = 2 })},
		{name: "协议主版本不同", reason: "不兼容", mutate: manifestEdit(func(manifest *Manifest) { manifest.ClusterProto = "2.0" })},
		{name: "路径含 ..", reason: "含 . 或 ..", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return addListedFile(t, entries, "account/../escape.json", []byte("x"), false)
		}},
		{name: "清单里的绝对路径", reason: "是绝对路径", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return addListedFile(t, entries, "account//etc/escape", []byte("x"), false)
		}},
		{name: "清单里的控制字符", reason: "含控制字符", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return addListedFile(t, entries, "account/a\nb.json", []byte("x"), false)
		}},
		{name: "清单里的非规范路径", reason: "不是规范路径", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return addListedFile(t, entries, "account/./account.json", []byte("x"), false)
		}},
		{name: "清单里的反斜杠", reason: "含反斜杠", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return addListedFile(t, entries, `account/a\b.json`, []byte("x"), false)
		}},
		{name: "绝对路径条目", reason: "\"/etc/escape\" 不在清单里", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return slices.Insert(entries, 1, regularEntry("/etc/escape", []byte("x")))
		}},
		{name: "穿越的条目", reason: "不在清单里", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return slices.Insert(entries, 1, regularEntry("account/../../escape", []byte("x")))
		}},
		{name: "符号链接条目", reason: "不是普通文件", mutate: retype("account/account.json", tar.TypeSymlink, "/etc/passwd")},
		{name: "硬链接条目", reason: "不是普通文件", mutate: retype("account/account.json", tar.TypeLink, "account/storage-state.json")},
		{name: "设备文件条目", reason: "不是普通文件", mutate: retype("account/account.json", tar.TypeChar, "")},
		{name: "命名管道条目", reason: "不是普通文件", mutate: retype("account/account.json", tar.TypeFifo, "")},
		{name: "目录条目", reason: "不是普通文件", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return slices.Insert(entries, 1, rawEntry{header: tar.Header{Typeflag: tar.TypeDir, Name: "account/camoufox-cache/", Mode: 0o700}})
		}},
		{name: "重复条目", reason: "重复", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			index := entryIndex(t, entries, "account/account.json")
			return slices.Insert(entries, index, rawEntry{header: entries[index].header, body: slices.Clone(entries[index].body)})
		}},
		{name: "清单外的条目", reason: "\"account/evil.json\" 不在清单里", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return slices.Insert(entries, 1, regularEntry("account/evil.json", []byte("x")))
		}},
		{name: "白名单外的文件", reason: "不是允许的账户文件", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return addListedFile(t, entries, "account/evil.json", []byte("x"), false)
		}},
		{name: "点开头的目录", reason: "不是允许的账户文件", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return addListedFile(t, entries, "account/.leases/x.lock", []byte("x"), false)
		}},
		{name: "不带缓存却有缓存文件", reason: "不是允许的账户文件", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			entries = addListedFile(t, entries, "account/camoufox-cache/x", []byte("x"), false)
			return editManifest(t, entries, func(manifest *Manifest) { manifest.WithCache = false })
		}},
		{name: "文件挡着另一个文件的上级目录", reason: "的上级目录", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			entries = addListedFile(t, entries, "account/camoufox-cache/a", []byte("x"), true)
			return addListedFile(t, entries, "account/camoufox-cache/a/b", []byte("y"), true)
		}},
		{name: "挡着上级目录的文件与它下面的文件之间按字节序夹着别的名字", reason: `"account/camoufox-cache/a" 挡着 "account/camoufox-cache/a/b/c"`,
			mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
				entries = addListedFile(t, entries, "account/camoufox-cache/a", []byte("x"), true)
				entries = addListedFile(t, entries, "account/camoufox-cache/a-c", []byte("y"), true)
				entries = addListedFile(t, entries, "account/camoufox-cache/a.d", []byte("y"), true)
				return addListedFile(t, entries, "account/camoufox-cache/a/b/c", []byte("z"), true)
			}},
		{name: "清单里的路径段超过 255 字节", reason: "路径的一段超过 255 字节", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return addListedFile(t, entries, "account/camoufox-cache/"+strings.Repeat("a", 256), []byte("x"), true)
		}},
		{name: "清单里的路径超过 1024 字节", reason: "路径超过 1024 字节", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return addListedFile(t, entries, "account/camoufox-cache/"+strings.Repeat(strings.Repeat("a", 200)+"/", 6)+"f", []byte("x"), true)
		}},
		{name: "清单里的路径超过 32 级", reason: "路径超过 32 级", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return addListedFile(t, entries, "account/camoufox-cache/"+strings.Repeat("d/", 31)+"f", []byte("x"), true)
		}},
		{name: "清单里很深很长的路径（文案只带开头一段）", reason: "（共 40024 字节）\": 路径超过 1024 字节", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return addListedFile(t, entries, "account/camoufox-cache/"+strings.Repeat("d/", 20000)+"f", []byte("x"), true)
		}},
		{name: "清单不是第一个条目", reason: "第一个条目不是 manifest.json", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return append(entries[1:], entries[0])
		}},
		{name: "清单不是 JSON", reason: "清单不是合法的 JSON", mutate: replaceBody(bundleManifestName, func([]byte) []byte { return []byte("{") })},
		{name: "缺少清单列出的文件", reason: "缺少清单列出的 account/runtime-state.json", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			return slices.Delete(entries, entryIndex(t, entries, "account/runtime-state.json"), entryIndex(t, entries, "account/runtime-state.json")+1)
		}},
		{name: "缺少必需文件", reason: "清单里缺少 storage-state.json", mutate: func(t *testing.T, entries []rawEntry) []rawEntry {
			entries = editManifest(t, entries, func(manifest *Manifest) {
				manifest.Files = slices.DeleteFunc(manifest.Files, func(file ManifestFile) bool { return file.Name == "account/storage-state.json" })
			})
			index := entryIndex(t, entries, "account/storage-state.json")
			return slices.Delete(entries, index, index+1)
		}},
		{name: "缺少 registries", reason: "缺少 registries.json", mutate: func(t *testing.T, entries []rawEntry) []rawEntry { return entries[:len(entries)-1] }},
		{name: "整个文件的 sha256 不符", reason: "文件的 sha256 与期望不符", expect: func(expect *Expect) { expect.SHA256 = sumOf([]byte("other")) }},
		{name: "期望的账户 ID 不合规", reason: "路径分隔符", expect: func(expect *Expect) { expect.AccountID = `a\b` }},
		{name: "压缩后超限", reason: "压缩后超过 64 字节", limits: func(limits *Limits) { limits.MaxCompressed = 64 }},
		{name: "单个文件超限", reason: "超过 16 字节", limits: func(limits *Limits) { limits.MaxFile = 16 }},
		{name: "解开后超限", reason: "解开后超过 100 字节", limits: func(limits *Limits) { limits.MaxTotal = 100 }},
		{name: "条目超限", reason: "条目超过 4 个", limits: func(limits *Limits) { limits.MaxEntries = 4 }},
		{name: "清单超限", reason: "清单超过 64 字节", limits: func(limits *Limits) { limits.MaxManifest = 64 }},
		{name: "registries 超限", reason: "registries.json 超过 8 字节", limits: func(limits *Limits) { limits.MaxRegistries = 8 }},
	}
	for index, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(root, fmt.Sprintf("case-%02d.tar.gz", index))
			if testCase.mutate != nil {
				writeRawBundle(t, path, testCase.mutate(t, cloneEntries(original)))
			} else {
				data, err := os.ReadFile(info.Path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			expect := Expect{AccountID: bundleTestAccount, Epoch: 8}
			if testCase.expect != nil {
				testCase.expect(&expect)
			}
			limits := DefaultLimits(false)
			if testCase.limits != nil {
				testCase.limits(&limits)
			}
			_, err := ExtractBundle(path, expect, parent, limits)
			if !errors.Is(err, ErrBundleInvalid) || !strings.Contains(err.Error(), testCase.reason) {
				t.Fatalf("应按账户包无效拒绝（%s）：%v", testCase.reason, err)
			}
			if strings.Contains(err.Error(), bundleTestCookie) {
				t.Fatalf("错误文案带出了认证文件内容：%v", err)
			}
			if names := listNames(t, parent); len(names) != 0 {
				t.Fatalf("拒绝后不应留下目录：%v", names)
			}
			// 只校验不解开：同样按这个原因拒绝
			if _, err := VerifyBundle(path, expect, limits); !errors.Is(err, ErrBundleInvalid) || !strings.Contains(err.Error(), testCase.reason) {
				t.Fatalf("只校验也应按账户包无效拒绝（%s）：%v", testCase.reason, err)
			}
		})
	}
}

// TestExtractBundleMalformedStreams 不是 gzip、空的 tar 与条目头声称巨大大小（读内容之前就按清单拒绝）的包都按 ErrBundleInvalid 拒绝
func TestExtractBundleMalformedStreams(t *testing.T) {
	root := t.TempDir()
	info, _ := exportTestBundle(t, root, false)
	parent := incomingParent(t, root)
	expect := Expect{AccountID: bundleTestAccount, Epoch: 8}

	notGzip := filepath.Join(root, "not-gzip.tar.gz")
	if err := os.WriteFile(notGzip, []byte("not a bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(root, "empty.tar.gz")
	writeRawBundle(t, empty, nil)

	// 清单正常，下一个条目头声称 1 GiB、后面没有内容（流在这里结束）：按清单的大小拒绝，不去读那 1 GiB
	huge := filepath.Join(root, "huge.tar.gz")
	entries := readRawBundle(t, info.Path)
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(compressed)
	manifest := entries[0]
	manifest.header.Size = int64(len(manifest.body))
	if err := archive.WriteHeader(&manifest.header); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(manifest.body); err != nil {
		t.Fatal(err)
	}
	if err := archive.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "account/account.json", Mode: 0o600, Size: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	if err := archive.Flush(); err == nil {
		t.Fatal("没写完内容时 Flush 应报错（只为确认流确实截断）")
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(huge, buffer.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{notGzip, empty, huge} {
		started := time.Now()
		if _, err := ExtractBundle(path, expect, parent, DefaultLimits(false)); !errors.Is(err, ErrBundleInvalid) {
			t.Fatalf("%s：应按账户包无效拒绝：%v", filepath.Base(path), err)
		}
		if _, err := VerifyBundle(path, expect, DefaultLimits(false)); !errors.Is(err, ErrBundleInvalid) {
			t.Fatalf("%s：只校验也应按账户包无效拒绝：%v", filepath.Base(path), err)
		}
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("%s：拒绝用了 %s", filepath.Base(path), elapsed)
		}
	}
	if names := listNames(t, parent); len(names) != 0 {
		t.Fatalf("拒绝后不应留下目录：%v", names)
	}
}

// TestExtractBundleLocalError 本机写不进去（上级目录不存在）不是账户包无效；错误文案不带服务器上的绝对路径，errors.Is 照常认出原因
func TestExtractBundleLocalError(t *testing.T) {
	root := t.TempDir()
	info, _ := exportTestBundle(t, root, false)
	_, err := ExtractBundle(info.Path, Expect{AccountID: bundleTestAccount, Epoch: 8}, filepath.Join(root, "missing"), DefaultLimits(false))
	if err == nil || errors.Is(err, ErrBundleInvalid) {
		t.Fatalf("上级目录不存在应报本机错误：%v", err)
	}
	if strings.Contains(err.Error(), root) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("错误文案不应带绝对路径、原因照常认出：%v", err)
	}
	_, err = ExtractBundle(filepath.Join(root, "absent.tar.gz"), Expect{AccountID: bundleTestAccount, Epoch: 8}, root, DefaultLimits(false))
	if err == nil || strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), "absent.tar.gz") {
		t.Fatalf("包不存在：错误文案只带文件名：%v", err)
	}
}

// TestValidBundlePathLimits 包内路径的上限：每段 255 字节、整条 1024 字节、32 段，正好到上限的通过，多一点的拒绝
func TestValidBundlePathLimits(t *testing.T) {
	// lengthPath 返回正好 length 字节、每段不超过 200 字节的路径
	lengthPath := func(length int) string {
		path := "camoufox-cache"
		for len(path)+1+200 <= length {
			path += "/" + strings.Repeat("b", 200)
		}
		if rest := length - len(path) - 1; rest > 0 {
			path += "/" + strings.Repeat("e", rest)
		}
		if len(path) != length {
			t.Fatalf("用例长度 %d 不是 %d", len(path), length)
		}
		return path
	}
	for _, valid := range []string{
		"camoufox-cache/" + strings.Repeat("a", maxBundleSegmentBytes),
		strings.Repeat("d/", maxBundlePathDepth-1) + "f",
		lengthPath(maxBundlePathBytes),
	} {
		if err := validBundlePath(valid); err != nil {
			t.Fatalf("到上限的路径应通过（%d 字节）：%v", len(valid), err)
		}
	}
	for path, reason := range map[string]string{
		"camoufox-cache/" + strings.Repeat("a", maxBundleSegmentBytes+1): "超过 255 字节",
		strings.Repeat("d/", maxBundlePathDepth) + "f":                   "超过 32 级",
		lengthPath(maxBundlePathBytes + 1):                               "超过 1024 字节",
	} {
		if err := validBundlePath(path); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("应拒绝（%s）：%v", reason, err)
		}
	}
}

// TestShadowedParent 挡着上级目录的判断：按字节序夹在中间的同前缀名（a-c、a.d 排在 a/ 之前）不影响；名字是另一个名字的前缀、但不是
// 它的上级目录（ab 与 a/…）不算
func TestShadowedParent(t *testing.T) {
	files := func(names ...string) map[string]ManifestFile {
		result := make(map[string]ManifestFile, len(names))
		for _, name := range names {
			result[name] = ManifestFile{Name: name}
		}
		return result
	}
	if _, _, conflict := shadowedParent(files("account/c/a", "account/c/ab", "account/c/a-c", "account/c/b/a")); conflict {
		t.Fatal("没有文件挡着上级目录")
	}
	parent, name, conflict := shadowedParent(files("account/c/a", "account/c/a-c", "account/c/a.d", "account/c/a/b/c", "account/c/z"))
	if !conflict || parent != "account/c/a" || name != "account/c/a/b/c" {
		t.Fatalf("应找出 a 挡着 a/b/c：%q %q %v", parent, name, conflict)
	}
	if parent, _, conflict := shadowedParent(files("account/c/x/y", "account/c/x/y/z/w")); !conflict || parent != "account/c/x/y" {
		t.Fatalf("隔了几级也算：%q %v", parent, conflict)
	}
}

// TestDefaultLimits 默认上限与 withDefaults：零值不会变成不限
func TestDefaultLimits(t *testing.T) {
	plain, cached := DefaultLimits(false), DefaultLimits(true)
	if plain.MaxCompressed != 64<<20 || plain.MaxTotal != 64<<20 || plain.MaxFile != 32<<20 || plain.MaxRegistries != 32<<20 ||
		plain.MaxManifest != 1<<20 || plain.MaxEntries != 64 {
		t.Fatalf("不带缓存：%+v", plain)
	}
	if cached.MaxCompressed != 384<<20 || cached.MaxTotal != 384<<20 || cached.MaxFile != 32<<20 || cached.MaxManifest != 16<<20 ||
		cached.MaxEntries != 50000 {
		t.Fatalf("带缓存：%+v", cached)
	}
	if (Limits{}).withDefaults() != plain {
		t.Fatalf("零值应补成不带缓存的默认值：%+v", (Limits{}).withDefaults())
	}
}

// TestFileSHA256 摘要为小写十六进制
func TestFileSHA256(t *testing.T) {
	path := filepath.Join(t.TempDir(), "abc")
	writeTestFile(t, path, "abc", 0o600)
	sum, size, err := FileSHA256(path)
	if err != nil || size != 3 || sum != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("FileSHA256 = %s %d %v", sum, size, err)
	}
}

// TestVerifyBundle 只校验不解开：通过时返回的清单与写出时相同、整个文件的 sha256 与大小与文件一致，不在任何地方写文件（包所在目录与上级
// 目录的内容不变）；带缓存的包同样逐项核对
func TestVerifyBundle(t *testing.T) {
	for _, withCache := range []bool{false, true} {
		root := t.TempDir()
		info, _ := exportTestBundle(t, root, withCache)
		before := listNames(t, filepath.Dir(info.Path))
		verified, err := VerifyBundle(info.Path, Expect{AccountID: bundleTestAccount, Epoch: 8}, DefaultLimits(withCache))
		if err != nil {
			t.Fatal(err)
		}
		if verified.Path != info.Path || verified.SHA256 != info.SHA256 || verified.Size != info.Size {
			t.Fatalf("带缓存=%v：校验结果 %s %d，写出时 %s %d", withCache, verified.SHA256, verified.Size, info.SHA256, info.Size)
		}
		gotManifest, _ := json.Marshal(verified.Manifest)
		wantManifest, _ := json.Marshal(info.Manifest)
		if !bytes.Equal(gotManifest, wantManifest) {
			t.Fatalf("带缓存=%v：校验出的清单与写出的不同", withCache)
		}
		if after := listNames(t, filepath.Dir(info.Path)); !slices.Equal(before, after) {
			t.Fatalf("带缓存=%v：只校验不应写文件：%v → %v", withCache, before, after)
		}
		// 期望的整个文件的 sha256 也照样核对
		if _, err := VerifyBundle(info.Path, Expect{AccountID: bundleTestAccount, Epoch: 8, SHA256: info.SHA256}, DefaultLimits(withCache)); err != nil {
			t.Fatal(err)
		}
	}
}

// failingReader 读完 data 之后返回 err（模拟读文件时的 I/O 错误）
type failingReader struct {
	data *bytes.Reader
	err  error
}

func (reader *failingReader) Read(buffer []byte) (int, error) {
	if reader.data.Len() == 0 {
		return 0, reader.err
	}
	return reader.data.Read(buffer)
}

// TestBundleReadErrorIsLocal 读账户包文件出错（I/O 错误，gzip 与 tar 会报成格式错误）时报本机读文件失败，不是 ErrBundleInvalid：
// 迁入按 internal 拒绝、迁出的补记按 internal 报，不会让主控当成包坏了
func TestBundleReadErrorIsLocal(t *testing.T) {
	root := t.TempDir()
	info, _ := exportTestBundle(t, root, false)
	data, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{"", t.TempDir()} {
		source := &bundleReader{reader: &failingReader{data: bytes.NewReader(data[:len(data)/2]), err: fs.ErrClosed}}
		_, err := extractBundle(source, Expect{AccountID: bundleTestAccount, Epoch: 8}, directory, DefaultLimits(false).withDefaults())
		if err == nil {
			t.Fatal("读到一半出错应报错")
		}
		local := source.local(err)
		if errors.Is(local, ErrBundleInvalid) || !errors.Is(local, fs.ErrClosed) {
			t.Fatalf("只校验=%v：读文件出错应报本机错误：%v", directory == "", local)
		}
	}
	// 没有读错误时原样返回（截断的包仍是账户包无效）
	truncated := &bundleReader{reader: bytes.NewReader(data[:len(data)/2])}
	_, err = extractBundle(truncated, Expect{AccountID: bundleTestAccount, Epoch: 8}, "", DefaultLimits(false).withDefaults())
	if !errors.Is(truncated.local(err), ErrBundleInvalid) {
		t.Fatalf("截断的包应为账户包无效：%v", err)
	}
}
