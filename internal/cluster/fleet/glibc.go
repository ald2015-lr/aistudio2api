package fleet

import (
	"debug/elf"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// glibcSymbolVersionPattern 为动态符号的版本里的 glibc 版本：GLIBC_x.y 或 GLIBC_x.y.z（GLIBC_PRIVATE 之类的不算）
var glibcSymbolVersionPattern = regexp.MustCompile(`^GLIBC_([0-9]{1,4}\.[0-9]{1,4}(?:\.[0-9]{1,4})?)$`)

// lddVersionPattern 为 ldd --version 第一行最后一段的 glibc 版本：x.y（个别发行版带第三段 x.y.z）
var lddVersionPattern = regexp.MustCompile(`^[0-9]{1,4}\.[0-9]{1,4}(?:\.[0-9]{1,4})?$`)

// errNotGlibc 为节点的 C 库不是 glibc（musl 等）
var errNotGlibc = errors.New("不是 glibc")

// RequiredGLIBC 读取程序（ELF）需要的最高 glibc 版本（D23，预检用来与节点的 glibc 比较）：没有 .dynamic 节时为静态编译
// （static 为真、version 为空，CGO_ENABLED=0 编出的就是这样）；否则取动态符号与导入符号的版本里 GLIBC_x.y[.z] 的最高者，
// 返回不带 GLIBC_ 前缀的 x.y[.z]（动态链接、但没有带版本的 glibc 符号时为空串）。错误不带绝对路径
func RequiredGLIBC(path string) (version string, static bool, err error) {
	defer func() { err = cluster.Pathless(err) }()
	file, err := elf.Open(path)
	if err != nil {
		return "", false, fmt.Errorf("读取程序的 ELF 格式: %w", err)
	}
	defer file.Close()
	if file.Section(".dynamic") == nil {
		return "", true, nil
	}
	consider := func(symbolVersion string) {
		match := glibcSymbolVersionPattern.FindStringSubmatch(symbolVersion)
		if match != nil && (version == "" || CompareGLIBC(match[1], version) > 0) {
			version = match[1]
		}
	}
	symbols, err := file.DynamicSymbols()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return "", false, fmt.Errorf("读取程序的动态符号: %w", err)
	}
	for _, symbol := range symbols {
		consider(symbol.Version)
	}
	imported, err := file.ImportedSymbols()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return "", false, fmt.Errorf("读取程序的导入符号: %w", err)
	}
	for _, symbol := range imported {
		consider(symbol.Version)
	}
	return version, false, nil
}

// ParseLddVersion 从 ldd --version 的第一行取 glibc 版本（最后一段，x.y），例如 “ldd (Ubuntu GLIBC 2.35-0ubuntu3.8) 2.35”
// 得 2.35。musl 的 ldd（“musl libc (x86_64)”）报“不是 glibc”；最后一段不是版本号时报错
func ParseLddVersion(firstLine string) (string, error) {
	line := strings.TrimSpace(firstLine)
	if strings.Contains(strings.ToLower(line), "musl") {
		return "", errNotGlibc
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", errors.New("读不出 glibc 的版本（ldd 没有输出）")
	}
	last := fields[len(fields)-1]
	if !lddVersionPattern.MatchString(last) {
		return "", errors.New("读不出 glibc 的版本（ldd 的输出不是常见的格式）")
	}
	return last, nil
}

// CompareGLIBC 比较两个 glibc 版本（x.y[.z]，不带 GLIBC_ 前缀）：a 较低为 -1、相同为 0、较高为 1。逐段按十进制数比较，缺的段
// 算 0（2.35 与 2.35.0 相同，2.2.5 低于 2.17）；不是数字的段算 0（输入已由 RequiredGLIBC 与 ParseLddVersion 校验过）
func CompareGLIBC(a, b string) int {
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for index := range max(len(left), len(right)) {
		l, r := glibcPart(left, index), glibcPart(right, index)
		switch {
		case l < r:
			return -1
		case l > r:
			return 1
		}
	}
	return 0
}

// glibcPart 返回版本的第 index 段的数值（没有这一段或不是数字时为 0）
func glibcPart(parts []string, index int) int {
	if index >= len(parts) {
		return 0
	}
	value, err := strconv.Atoi(parts[index])
	if err != nil || value < 0 {
		return 0
	}
	return value
}
