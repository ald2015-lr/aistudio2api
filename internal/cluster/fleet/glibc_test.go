package fleet

import (
	"debug/elf"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// buildStaticProgram 在 dir 里用 CGO_ENABLED=0 go build 编一个最小的 Linux 程序（只用标准库，不联网：GOTOOLCHAIN=local、
// GOFLAGS 置空；flags 为另加的编译参数，例如 -buildmode=pie），返回它的路径；找不到 go 命令时跳过
func buildStaticProgram(t *testing.T, dir string, flags ...string) string {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		if root := os.Getenv("GOROOT"); root != "" {
			goTool = filepath.Join(root, "bin", "go")
		}
		if _, statErr := os.Stat(goTool); goTool == "" || statErr != nil {
			t.Skip("找不到 go 命令，跳过要编译小程序的测试")
		}
	}
	source := filepath.Join(dir, "src")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "go.mod"), []byte("module tiny\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "tiny")
	arguments := append([]string{"build", "-trimpath", "-buildvcs=false"}, flags...)
	command := exec.Command(goTool, append(arguments, "-o", output, ".")...)
	command.Dir = source
	command.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH, "GOTOOLCHAIN=local",
		"GOFLAGS=", "GOWORK=off", "GO111MODULE=on")
	if combined, err := command.CombinedOutput(); err != nil {
		t.Fatalf("编译小程序失败：%v\n%s", err, combined)
	}
	return output
}

func TestRequiredGLIBCDynamic(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("只在 Linux 上读 /bin/ls")
	}
	if _, err := os.Stat("/bin/ls"); err != nil {
		t.Skip("没有 /bin/ls")
	}
	version, static, err := RequiredGLIBC("/bin/ls")
	if err != nil {
		t.Fatalf("读 /bin/ls：%v", err)
	}
	if static {
		t.Fatal("/bin/ls 不应是静态编译的")
	}
	if version == "" {
		t.Skip("/bin/ls 没有带版本的 glibc 符号（不是 glibc 的系统）")
	}
	if !regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`).MatchString(version) {
		t.Fatalf("版本 %q 的格式不对", version)
	}
	// glibc 的符号版本最低是 2.2.5（x86_64）；任何带版本的 glibc 程序都不会低于 2.0
	if CompareGLIBC(version, "2.0") <= 0 {
		t.Fatalf("版本 %q 不应不高于 2.0", version)
	}
	// 取的是最高的版本（预检拿它与节点的 glibc 比较，取低了老 glibc 的节点也会通过预检）：测试自己从 /bin/ls 的符号里求出最高与
	// 最低的版本（glibc 系统的 /bin/ls 总用到好几个版本，两者不同才分辨得出）
	highest, lowest := glibcVersionRange(t, "/bin/ls")
	if version != highest || highest == lowest {
		t.Fatalf("RequiredGLIBC 得 %q，/bin/ls 需要的最高版本为 %q（最低 %q，两者应不同）", version, highest, lowest)
	}
	// 不是 ELF 的文件：报错，不带绝对路径
	dir := t.TempDir()
	notELF := filepath.Join(dir, "not-elf")
	if err := os.WriteFile(notELF, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := RequiredGLIBC(notELF); err == nil || strings.Contains(err.Error(), dir) {
		t.Fatalf("不是 ELF：%v", err)
	}
	if _, _, err := RequiredGLIBC(filepath.Join(dir, "missing")); err == nil || strings.Contains(err.Error(), dir) {
		t.Fatalf("不存在：%v", err)
	}
}

// glibcVersionRange 用 debug/elf 读程序的动态符号与导入符号，返回其中 GLIBC_x.y[.z] 的最高与最低版本（测试自己算）
func glibcVersionRange(t *testing.T, path string) (highest, lowest string) {
	t.Helper()
	file, err := elf.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var versions []string
	dynamic, err := file.DynamicSymbols()
	if err != nil {
		t.Fatal(err)
	}
	for _, symbol := range dynamic {
		versions = append(versions, symbol.Version)
	}
	imported, err := file.ImportedSymbols()
	if err != nil {
		t.Fatal(err)
	}
	for _, symbol := range imported {
		versions = append(versions, symbol.Version)
	}
	for _, version := range versions {
		version, found := strings.CutPrefix(version, "GLIBC_")
		if !found || !regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`).MatchString(version) {
			continue
		}
		if highest == "" || CompareGLIBC(version, highest) > 0 {
			highest = version
		}
		if lowest == "" || CompareGLIBC(version, lowest) < 0 {
			lowest = version
		}
	}
	return highest, lowest
}

func TestRequiredGLIBCStatic(t *testing.T) {
	program := buildStaticProgram(t, t.TempDir())
	version, static, err := RequiredGLIBC(program)
	if err != nil {
		t.Fatalf("读静态程序：%v", err)
	}
	if !static || version != "" {
		t.Fatalf("CGO_ENABLED=0 编出的程序应是静态的：static=%v version=%q", static, version)
	}
}

func TestParseLddVersion(t *testing.T) {
	good := map[string]string{
		"ldd (Ubuntu GLIBC 2.35-0ubuntu3.8) 2.35":     "2.35",
		"ldd (Ubuntu GLIBC 2.39-0ubuntu8.3) 2.39\r\n": "2.39",
		"ldd (GNU libc) 2.17":                         "2.17",
		"ldd (Debian GLIBC 2.31-13+deb11u5) 2.31":     "2.31",
		"  ldd (GNU libc) 2.28  ":                     "2.28",
		"2.35":                                        "2.35",
		"ldd (GNU libc) 2.12.2":                       "2.12.2",
	}
	for line, want := range good {
		got, err := ParseLddVersion(line)
		if err != nil || got != want {
			t.Errorf("%q → %q, %v（应为 %q）", line, got, err, want)
		}
	}
	got, err := ParseLddVersion("musl libc (x86_64)")
	if !errors.Is(err, errNotGlibc) || got != "" || err.Error() != "不是 glibc" {
		t.Errorf("musl → %q, %v", got, err)
	}
	for _, line := range []string{"", "   ", "ldd (GNU libc) abc", "ldd: command not found", "ldd (GNU libc) 2", "ldd (GNU libc) 2.35;rm"} {
		if got, err := ParseLddVersion(line); err == nil {
			t.Errorf("%q 应报错，得到 %q", line, got)
		}
	}
}

func TestCompareGLIBC(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"2.35", "2.34", 1},
		{"2.34", "2.35", -1},
		{"2.35", "2.35", 0},
		{"2.35", "2.35.0", 0},
		{"2.2.5", "2.17", -1},
		{"2.17", "2.2.5", 1},
		{"2.4", "2.10", -1},
		{"2.10", "2.4", 1},
		{"3.0", "2.99", 1},
		{"2.35.1", "2.35", 1},
	}
	for _, c := range cases {
		if got := CompareGLIBC(c.a, c.b); got != c.want {
			t.Errorf("CompareGLIBC(%q, %q) = %d（应为 %d）", c.a, c.b, got, c.want)
		}
	}
}
