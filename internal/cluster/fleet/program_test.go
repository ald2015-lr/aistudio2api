package fleet

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// programTestFile 写一个测试文件（含上级目录）并设好修改时间
func programTestFile(t *testing.T, path, content string, mode os.FileMode, modTime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

// tinyBinary 把一个小程序放到 path（D24：测试装的是 /bin/sleep 的副本，没有时写几个字节代替），marker 不为空时追加在末尾
// （得到内容不同的程序）
func tinyBinary(t *testing.T, path, marker string, modTime time.Time) {
	t.Helper()
	content, err := os.ReadFile("/bin/sleep")
	if err != nil {
		content = []byte("\x7fELF tiny test program")
	}
	programTestFile(t, path, string(content)+marker, 0o755, modTime)
}

// copyTestFile 把 source 复制到 target（0755）
func copyTestFile(t *testing.T, source, target string) {
	t.Helper()
	content, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, content, 0o755); err != nil {
		t.Fatal(err)
	}
}

// sha256OfFile 返回文件的 sha256（测试里自己算）
func sha256OfFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// makeProgramDir 建一个程序目录：程序、start.sh、.env.example 与 tools（含不该收的 notes.txt、README、子目录与符号链接）。
// 返回的是解析过符号链接的路径（临时目录本身可能经过符号链接，bundleSourceFor 交出的是 EvalSymlinks 之后的）
func makeProgramDir(t *testing.T, binaryTime time.Time) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "build")
	other := binaryTime.Add(-48 * time.Hour)
	tinyBinary(t, filepath.Join(dir, "aistudio2api"), "", binaryTime)
	programTestFile(t, filepath.Join(dir, "start.sh"), "#!/bin/bash\necho start\n", 0o700, other)
	programTestFile(t, filepath.Join(dir, ".env.example"), "PROXY=\n", 0o600, other)
	programTestFile(t, filepath.Join(dir, ".env"), "PROXY_API_KEY=secret\n", 0o600, other)
	programTestFile(t, filepath.Join(dir, "tools", "report.sh"), "#!/bin/bash\necho report\n", 0o644, other)
	programTestFile(t, filepath.Join(dir, "tools", "test_downgrade.py"), "print(1)\n", 0o755, other)
	programTestFile(t, filepath.Join(dir, "tools", "notes.txt"), "not shipped\n", 0o644, other)
	programTestFile(t, filepath.Join(dir, "tools", "README"), "not shipped\n", 0o644, other)
	programTestFile(t, filepath.Join(dir, "tools", "sub", "inner.sh"), "echo inner\n", 0o755, other)
	programTestFile(t, filepath.Join(dir, "runtime", "cluster", "state.json"), "{}\n", 0o600, other)
	if err := os.Symlink("../.env", filepath.Join(dir, "tools", "link.sh")); err != nil {
		t.Fatal(err)
	}
	return dir
}

// bundleHeader 为测试读出的程序包里的一个条目
type bundleHeader struct {
	header  *tar.Header
	content []byte
}

// readBundle 读程序包：gzip 头（不带文件名与时间）与各条目
func readBundle(t *testing.T, path string) []bundleHeader {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	zipped, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	if zipped.Name != "" || !zipped.ModTime.IsZero() || zipped.Comment != "" {
		t.Fatalf("gzip 头带了文件名或时间：%+v", zipped.Header)
	}
	archive := tar.NewReader(zipped)
	var entries []bundleHeader
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(archive)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, bundleHeader{header: header, content: content})
	}
	return entries
}

// bundleNames 返回缓存目录里的程序包文件名（排序）
func bundleNames(t *testing.T, cacheDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	return names
}

func TestBuildBundleDeterministic(t *testing.T) {
	binaryTime := time.Unix(1_765_000_000, 0).Add(700 * time.Millisecond)
	dir := makeProgramDir(t, binaryTime)
	source := BundleSource{Dir: dir, Binary: filepath.Join(dir, "aistudio2api")}
	cacheDir := filepath.Join(t.TempDir(), "runtime", "cluster", "bundles")
	clock := time.Unix(1_765_100_000, 0)
	tick := func() func() time.Time {
		clock = clock.Add(time.Minute)
		at := clock
		return func() time.Time { return at }
	}

	first, err := BuildBundle(source, cacheDir, BundleOptions{GzipLevel: gzip.NoCompression}, tick())
	if err != nil {
		t.Fatalf("生成程序包：%v", err)
	}
	if first.Path != filepath.Join(cacheDir, first.SHA256+".tar.gz") {
		t.Fatalf("程序包的路径 %q", first.Path)
	}
	if got := sha256OfFile(t, first.Path); got != first.SHA256 {
		t.Fatalf("SHA256 %s 与文件 %s 不符", first.SHA256, got)
	}
	if got := sha256OfFile(t, source.Binary); got != first.BinarySHA256 {
		t.Fatalf("BinarySHA256 %s 与程序 %s 不符", first.BinarySHA256, got)
	}
	// D23：bundle 步骤的输出要打印装到节点上的程序的 sha256。BinaryOutputLine 经 Runner（两次打码）写进 provision.json 之后仍在，
	// 四段连起来即程序的 sha256；同一步里原样写的 BinarySHA256 被换成 [已打码]（证明这里的打码器在起作用）
	progressPath := filepath.Join(t.TempDir(), "nodes", "n-0a1b2c3d", "provision.json")
	steps := okSteps()
	steps[StepBundle] = func(_ context.Context, sc *StepContext) error {
		fmt.Fprintln(sc.Output, first.BinaryOutputLine())
		fmt.Fprintln(sc.Output, "原样 "+first.BinarySHA256)
		return nil
	}
	progress := NewProgress()
	runner := &Runner{Path: progressPath, Now: (&testClock{at: clock}).now, Steps: steps}
	if err := runner.Run(context.Background(), &progress, 0); err != nil {
		t.Fatal(err)
	}
	saved, _ := readProgressFile(t, progressPath)
	var shipped []string
	for _, step := range saved.Steps {
		if step.Name == StepBundle {
			shipped = step.Output
		}
	}
	const shippedPrefix = "装到节点上的程序 sha256 "
	if len(shipped) != 2 || !strings.HasPrefix(shipped[0], shippedPrefix) || shipped[1] != "原样 [已打码]" {
		t.Fatalf("bundle 步骤的输出 %q", shipped)
	}
	groups := strings.Fields(strings.TrimPrefix(shipped[0], shippedPrefix))
	if len(groups) != 4 || strings.Join(groups, "") != sha256OfFile(t, source.Binary) {
		t.Fatalf("输出里的程序 sha256 %q（应为 %s 分四段）", groups, sha256OfFile(t, source.Binary))
	}
	info, err := os.Stat(first.Path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != first.Size {
		t.Fatalf("Size %d 与文件 %d 不符", first.Size, info.Size())
	}
	if runtime.GOOS != "windows" {
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("程序包的权限 %o", mode)
		}
		dirInfo, err := os.Stat(cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		if mode := dirInfo.Mode().Perm(); mode != 0o700 {
			t.Fatalf("缓存目录的权限 %o", mode)
		}
	}

	// 条目：按名字排序、只有分发器收的这几项；属主 0、不写用户名；权限；修改时间一律为程序的（精确到秒）
	entries := readBundle(t, first.Path)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.header.Name)
	}
	wantNames := []string{".env.example", "aistudio2api", "start.sh", "tools/", "tools/report.sh", "tools/test_downgrade.py"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("条目 %q（应为 %q）", names, wantNames)
	}
	// 与分发器 install-bundle 的白名单同一条规则（附录 A）
	allowed := regexp.MustCompile(`^(aistudio2api|start\.sh|\.env\.example|tools/|tools/[A-Za-z0-9_.-]+\.(sh|py))$`)
	wantModes := map[string]int64{".env.example": 0o644, "aistudio2api": 0o755, "start.sh": 0o755, "tools/": 0o755,
		"tools/report.sh": 0o755, "tools/test_downgrade.py": 0o644}
	wantContent := map[string]string{".env.example": "PROXY=\n", "start.sh": "#!/bin/bash\necho start\n",
		"tools/report.sh": "#!/bin/bash\necho report\n", "tools/test_downgrade.py": "print(1)\n"}
	binaryContent, err := os.ReadFile(source.Binary)
	if err != nil {
		t.Fatal(err)
	}
	wantContent["aistudio2api"] = string(binaryContent)
	for _, entry := range entries {
		header := entry.header
		if !allowed.MatchString(header.Name) {
			t.Fatalf("条目 %q 不在分发器的白名单里", header.Name)
		}
		wantType := byte(tar.TypeReg)
		if strings.HasSuffix(header.Name, "/") {
			wantType = tar.TypeDir
		}
		if header.Typeflag != wantType || header.Mode != wantModes[header.Name] {
			t.Fatalf("%s 的类型 %c、权限 %o", header.Name, header.Typeflag, header.Mode)
		}
		if header.Uid != 0 || header.Gid != 0 || header.Uname != "" || header.Gname != "" {
			t.Fatalf("%s 的属主 %d/%d %q/%q", header.Name, header.Uid, header.Gid, header.Uname, header.Gname)
		}
		if !header.ModTime.Equal(binaryTime.Truncate(time.Second)) {
			t.Fatalf("%s 的修改时间 %v（应为程序的 %v）", header.Name, header.ModTime, binaryTime.Truncate(time.Second))
		}
		if want, ok := wantContent[header.Name]; ok && string(entry.content) != want {
			t.Fatalf("%s 的内容不对", header.Name)
		}
	}

	// 同样的输入再生成一次：sha256 相同，复用缓存里的那个（同一个文件，没有重写），修改时间改为这次的 now
	firstInfo, err := os.Stat(first.Path)
	if err != nil {
		t.Fatal(err)
	}
	now := tick()
	second, err := BuildBundle(source, cacheDir, BundleOptions{GzipLevel: gzip.NoCompression}, now)
	if err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Fatalf("第二次 %+v 与第一次 %+v 不同", second, first)
	}
	secondInfo, err := os.Stat(second.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(firstInfo, secondInfo) {
		t.Fatal("缓存命中时不应重写程序包")
	}
	if !secondInfo.ModTime().Equal(now()) {
		t.Fatalf("用到的程序包的修改时间 %v（应为 %v）", secondInfo.ModTime(), now())
	}
	if names := bundleNames(t, cacheDir); len(names) != 1 {
		t.Fatalf("缓存目录 %q", names)
	}
	// 缓存里同名的程序包内容坏了：不复用，换成新生成的（否则坏包会一直被上传、被分发器以 sha256 不符拒绝）
	if err := os.WriteFile(first.Path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	repaired, err := BuildBundle(source, cacheDir, BundleOptions{GzipLevel: gzip.NoCompression}, tick())
	if err != nil {
		t.Fatal(err)
	}
	if repaired != first || sha256OfFile(t, first.Path) != first.SHA256 {
		t.Fatalf("缓存里的坏包：%+v，文件的 sha256 %s（应为 %s）", repaired, sha256OfFile(t, first.Path), first.SHA256)
	}
	if mode := fileMode(t, first.Path); runtime.GOOS != "windows" && mode != 0o600 {
		t.Fatalf("换掉坏包之后的权限 %o", mode)
	}

	// 默认压缩级别：同样确定（两次相同），与不压缩的不同
	compressed, err := BuildBundle(source, cacheDir, BundleOptions{GzipLevel: gzip.DefaultCompression}, tick())
	if err != nil {
		t.Fatal(err)
	}
	again, err := BuildBundle(source, cacheDir, BundleOptions{GzipLevel: gzip.DefaultCompression}, tick())
	if err != nil {
		t.Fatal(err)
	}
	if compressed.SHA256 != again.SHA256 || compressed.SHA256 == first.SHA256 || compressed.BinarySHA256 != first.BinarySHA256 {
		t.Fatalf("默认压缩：%s %s（不压缩 %s）", compressed.SHA256, again.SHA256, first.SHA256)
	}
	if entries := readBundle(t, compressed.Path); len(entries) != len(wantNames) {
		t.Fatalf("默认压缩的条目数 %d", len(entries))
	}

	// 只留最近用过的 3 个：先清掉，再按 A、B、C 生成，再用一次 A，再生成 D → 留 C、A、D，B 被删
	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatal(err)
	}
	build := func(marker string) Bundle {
		t.Helper()
		tinyBinary(t, source.Binary, marker, binaryTime)
		bundle, err := BuildBundle(source, cacheDir, BundleOptions{GzipLevel: gzip.NoCompression}, tick())
		if err != nil {
			t.Fatal(err)
		}
		return bundle
	}
	a, b, c := build("A"), build("B"), build("C")
	if names := bundleNames(t, cacheDir); len(names) != 3 {
		t.Fatalf("三个程序包：%q", names)
	}
	if reused := build("A"); reused.SHA256 != a.SHA256 {
		t.Fatal("同一个程序应得到同一个程序包")
	}
	d := build("D")
	want := []string{a.SHA256 + ".tar.gz", c.SHA256 + ".tar.gz", d.SHA256 + ".tar.gz"}
	slices.Sort(want)
	if names := bundleNames(t, cacheDir); !slices.Equal(names, want) {
		t.Fatalf("缓存 %q（应为 %q；B=%s 最久没用）", names, want, b.SHA256)
	}

	// 留下的临时文件：超过一小时的删掉，新的不动（可能正在生成）
	stale := filepath.Join(cacheDir, ".build-123.tmp")
	fresh := filepath.Join(cacheDir, ".build-456.tmp")
	programTestFile(t, stale, "partial", 0o600, clock.Add(-2*time.Hour))
	programTestFile(t, fresh, "partial", 0o600, clock)
	build("D")
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("超过一小时的临时文件没删：%v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("新的临时文件被删了：%v", err)
	}
}

// fakeRevisions 为注入的构建信息：按路径返回
type fakeRevisions map[string]buildRevision

func (f fakeRevisions) read(path string) (buildRevision, error) {
	if revision, ok := f[path]; ok {
		return revision, nil
	}
	return buildRevision{}, errors.New("没有构建信息")
}

// randomRevision 返回 40 位十六进制的版本号（运行时生成）
func randomRevision(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw)
}

func TestBundleAlternativeBinary(t *testing.T) {
	binaryTime := time.Unix(1_765_000_000, 0)
	dir := makeProgramDir(t, binaryTime)
	running := filepath.Join(dir, "aistudio2api")
	alternative := filepath.Join(dir, NodeBinaryName)
	staticProgram := buildStaticProgram(t, t.TempDir())
	revision, otherRevision := randomRevision(t), randomRevision(t)

	// 没有 aistudio2api-node：装正在运行的程序，没有说明
	source, notes, err := bundleSourceFor(running, fakeRevisions{}.read)
	if err != nil || source.Dir != dir || source.Binary != running || len(notes) != 0 {
		t.Fatalf("没有 aistudio2api-node：%+v %q %v", source, notes, err)
	}
	// 经符号链接运行：目录取链接指向的真实目录
	linkDir := t.TempDir()
	link := filepath.Join(linkDir, "aistudio2api")
	if err := os.Symlink(running, link); err != nil {
		t.Fatal(err)
	}
	if source, _, err := bundleSourceFor(link, fakeRevisions{}.read); err != nil || source.Dir != dir || source.Binary != running {
		t.Fatalf("经符号链接：%+v %v", source, err)
	}

	// 静态、同一版本、vcs.modified=false：用它，说明里带它的 sha256（分四段，连起来即 sha256sum 的结果）
	copyTestFile(t, staticProgram, alternative)
	clean := fakeRevisions{running: {Revision: revision}, alternative: {Revision: revision}}
	source, notes, err = bundleSourceFor(running, clean.read)
	if err != nil || source.Binary != alternative || source.Dir != dir || len(notes) != 1 {
		t.Fatalf("可用的 aistudio2api-node：%+v %q %v", source, notes, err)
	}
	sum := sha256OfFile(t, alternative)
	grouped := regexp.MustCompile(`sha256 ([0-9a-f]{16}) ([0-9a-f]{16}) ([0-9a-f]{16}) ([0-9a-f]{16})`).FindStringSubmatch(notes[0])
	if grouped == nil || strings.Join(grouped[1:], "") != sum || !strings.Contains(notes[0], revision[:12]) {
		t.Fatalf("说明 %q 里没有 sha256 %s 或版本", notes[0], sum)
	}
	if strings.Contains(notes[0], dir) {
		t.Fatalf("说明里有绝对路径：%q", notes[0])
	}
	// 程序包里装的是它（名字仍是 aistudio2api）
	bundle, err := BuildBundle(source, filepath.Join(t.TempDir(), "bundles"), BundleOptions{GzipLevel: gzip.NoCompression}, nil)
	if err != nil || bundle.BinarySHA256 != sum {
		t.Fatalf("用 aistudio2api-node 生成程序包：%+v %v", bundle, err)
	}

	ignored := func(name string, revisions fakeRevisions, want string) {
		t.Helper()
		source, notes, err := bundleSourceFor(running, revisions.read)
		if err != nil || source.Binary != running || len(notes) != 1 {
			t.Fatalf("%s：%+v %q %v", name, source, notes, err)
		}
		if !strings.Contains(notes[0], want) || !strings.Contains(notes[0], "不用它") || strings.Contains(notes[0], dir) {
			t.Fatalf("%s 的说明 %q（应含 %q 与“不用它”）", name, notes[0], want)
		}
	}
	ignored("版本不同", fakeRevisions{running: {Revision: revision}, alternative: {Revision: otherRevision}}, "不同")
	ignored("有未提交的改动", fakeRevisions{running: {Revision: revision}, alternative: {Revision: revision, Modified: true}},
		"未提交改动")
	ignored("读不出正在运行的程序的版本", fakeRevisions{alternative: {Revision: revision}}, "正在运行的程序的版本")
	ignored("正在运行的程序没有版本", fakeRevisions{running: {}, alternative: {Revision: revision}}, "正在运行的程序的版本")
	ignored("读不出 aistudio2api-node 的版本", fakeRevisions{running: {Revision: revision}}, NodeBinaryName+" 的版本")

	// CGO_ENABLED=0 加 -buildmode=pie 编出的：有 .dynamic 节，但不需要 GLIBC_ 版本、也不依赖共享库，算 D23 的静态，用它
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		pie := buildStaticProgram(t, t.TempDir(), "-buildmode=pie")
		if version, static, err := RequiredGLIBC(pie); err != nil || static || version != "" {
			t.Fatalf("PIE 程序：static=%v version=%q %v（应有 .dynamic 节、没有 glibc 版本）", static, version, err)
		}
		copyTestFile(t, pie, alternative)
		source, notes, err := bundleSourceFor(running, clean.read)
		if err != nil || source.Binary != alternative || len(notes) != 1 || !strings.Contains(notes[0], "改用") {
			t.Fatalf("PIE 的 aistudio2api-node：%+v %q %v", source, notes, err)
		}
	}

	// 动态链接的（需要 glibc）：不用它，说明里告诉用户怎么编
	if content, err := os.ReadFile("/bin/ls"); err == nil && runtime.GOOS == "linux" {
		if err := os.WriteFile(alternative, content, 0o755); err != nil {
			t.Fatal(err)
		}
		ignored("动态链接", clean, "CGO_ENABLED=0 go build -trimpath -o aistudio2api-node ./cmd/aistudio2api")
	}
	// 不是 ELF
	if err := os.WriteFile(alternative, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ignored("不是 ELF", clean, "读不出")
	// 符号链接与目录：不是普通文件
	if err := os.Remove(alternative); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(staticProgram, alternative); err != nil {
		t.Fatal(err)
	}
	ignored("符号链接", clean, "不是普通文件")
	if err := os.Remove(alternative); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(alternative, 0o755); err != nil {
		t.Fatal(err)
	}
	ignored("目录", clean, "不是普通文件")

	// 真的构建信息：-buildvcs=false 编出的程序没有 vcs.revision；不是 Go 程序时报错
	got, err := readBuildRevision(staticProgram)
	if err != nil || got.Revision != "" || !got.Modified {
		t.Fatalf("没有版本信息的程序：%+v %v", got, err)
	}
	if _, err := readBuildRevision(filepath.Join(dir, "start.sh")); err == nil {
		t.Fatal("不是 Go 程序应报错")
	}
}

func TestBundleNeedsStartSh(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "program")
	binary := filepath.Join(dir, "aistudio2api")
	tinyBinary(t, binary, "", time.Unix(1_765_000_000, 0))
	check := func(name string, err error) {
		t.Helper()
		if err == nil || err.Error() != "程序目录里没有 start.sh，主控要从 ./start.sh build 编出的程序目录运行才能装机" {
			t.Fatalf("%s：%v", name, err)
		}
		if strings.Contains(err.Error(), dir) {
			t.Fatalf("%s：错误里有绝对路径：%v", name, err)
		}
	}
	_, _, err := bundleSourceFor(binary, fakeRevisions{}.read)
	check("没有 start.sh", err)
	_, err = BuildBundle(BundleSource{Dir: dir, Binary: binary}, filepath.Join(t.TempDir(), "bundles"), BundleOptions{}, nil)
	check("BuildBundle 没有 start.sh", err)
	if err := os.Mkdir(filepath.Join(dir, "start.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err = bundleSourceFor(binary, fakeRevisions{}.read)
	check("start.sh 是目录", err)
	// 程序本身不存在：错误不带绝对路径
	_, _, err = bundleSourceFor(filepath.Join(dir, "missing"), fakeRevisions{}.read)
	if err == nil || strings.Contains(err.Error(), dir) {
		t.Fatalf("程序不存在：%v", err)
	}
	_, err = BuildBundle(BundleSource{Dir: dir, Binary: filepath.Join(dir, "missing")}, filepath.Join(t.TempDir(), "b"), BundleOptions{}, nil)
	if err == nil || strings.Contains(err.Error(), dir) {
		t.Fatalf("BuildBundle 程序不存在：%v", err)
	}
	if !bytes.Contains([]byte(err.Error()), []byte("程序")) {
		t.Fatalf("BuildBundle 程序不存在的文案：%v", err)
	}
}
