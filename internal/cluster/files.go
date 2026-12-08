package cluster

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// 集群目录一律 0700、文件一律 0600：账户包、镜像与归属表里有登录状态（Cookie）与账户自带代理，按机密对待
const (
	dirMode  os.FileMode = 0o700
	fileMode os.FileMode = 0o600
)

// ErrTargetExists 表示移动或改名的目标已经存在：一律不覆盖，由调用方按此刻的状态决定（重放、报残留或报冲突）
var ErrTargetExists = errors.New("目标已存在")

// ErrSourceRemains 表示跨设备移动已经把目录复制到目标、源目录已改成隐藏名（MovedAsidePrefix 开头，目录扫描与启动载入都跳过），只是没有
// 删干净：目标已经完整可用，留下的隐藏目录由 RemoveMovedAside 清理。总是包在 *MovedError 里返回
var ErrSourceRemains = errors.New("已移动，隐藏起来的源目录没有删干净")

// ErrNotDurable 表示移动或改名已经完成，只是之后同步目录失败（目录项可能还没落盘）。总是包在 *MovedError 里返回
var ErrNotDurable = errors.New("已移动，同步目录失败")

// MovedError 表示移动已经完成（目标完整可用，源不再以原名存在），只是之后的收尾没有完成：同步目录失败（ErrNotDurable）、隐藏起来的源目录
// 没有删干净（ErrSourceRemains）、释放锁失败等。调用方按移动成功继续，另记一行 WARN；文案即 Err 的文案
type MovedError struct{ Err error }

func (e *MovedError) Error() string { return e.Err.Error() }
func (e *MovedError) Unwrap() error { return e.Err }

// Moved 判断移动类操作（MoveDir 与 aistudio 的 MoveOut、MoveIn）返回的错误是否表示移动已经完成：nil 或 *MovedError。其余错误都表示没有
// 移动（源原样，目标不在或是调用方要处理的残留）
func Moved(err error) bool {
	var moved *MovedError
	return err == nil || errors.As(err, &moved)
}

// AfterMove 合并移动的结果与之后的收尾错误（如释放锁失败）：later 为 nil 时原样返回 moveErr；移动已经完成时合并进 *MovedError（仍按移动
// 成功）；没有移动时两者合并（仍按移动失败）
func AfterMove(moveErr, later error) error {
	switch {
	case later == nil:
		return moveErr
	case moveErr == nil:
		return &MovedError{Err: fmt.Errorf("已移动，之后的收尾失败: %w", later)}
	case Moved(moveErr):
		return &MovedError{Err: errors.Join(moveErr, later)}
	}
	return errors.Join(moveErr, later)
}

// MovedAsidePrefix 为跨设备移动时源目录复制到位之后改成的隐藏名的前缀（点开头：目录扫描与启动载入都跳过）：删除中途被强杀时留下的由
// RemoveMovedAside 删除
const MovedAsidePrefix = ".moved-"

// movedAsideLabelBytes 为隐藏名里保留的原目录名的字节上限（隐藏名不超过文件名上限 255 字节）
const movedAsideLabelBytes = 64

// renameFunc、syncDirFunc、removeAllFunc 为改名、同步目录与递归删除，只给测试替换（模拟跨设备的 EXDEV、改名之前目标出现、同步失败、
// 删除中途被打断等）；生产为 os.Rename、SyncDir、os.RemoveAll
var (
	renameFunc    = os.Rename
	syncDirFunc   = SyncDir
	removeAllFunc = os.RemoveAll
)

// pathlessError 为 Pathless 改写过文案的错误：Unwrap 返回原来的错误
type pathlessError struct {
	text string
	err  error
}

func (e *pathlessError) Error() string { return e.text }
func (e *pathlessError) Unwrap() error { return e.err }

// Pathless 返回不带服务器上绝对路径的错误（写进日志、迁出与迁入的结果，C2 起回给主控并在页面显示）：错误链里 *fs.PathError 与
// *os.LinkError 的绝对路径在 roots 之一下面时写成“该目录名/相对路径”，否则只留最后两级（见 ShortPath）；文案里另外出现的 roots
// （如账户目录的说明里带的路径）写成它的目录名。Unwrap 仍返回原来的错误：errors.Is 判断 ENOSPC、EXDEV、fs.ErrNotExist 与各哨兵错误、
// errors.As 取具体类型都照常成立。err 为 nil 或文案里没有要改写的路径时原样返回
func Pathless(err error, roots ...string) error {
	if err == nil {
		return nil
	}
	cleanRoots := make([]string, 0, len(roots))
	for _, root := range roots {
		if root = filepath.Clean(root); filepath.IsAbs(root) && filepath.Dir(root) != root {
			cleanRoots = append(cleanRoots, root)
		}
	}
	// 长的先比：一个根目录可能在另一个下面
	sort.Slice(cleanRoots, func(left, right int) bool { return len(cleanRoots[left]) > len(cleanRoots[right]) })
	replacements := make(map[string]string)
	collectErrorPaths(err, cleanRoots, replacements)
	for _, root := range cleanRoots {
		if _, listed := replacements[root]; !listed {
			replacements[root] = filepath.Base(root)
		}
	}
	olds := make([]string, 0, len(replacements))
	for old := range replacements {
		olds = append(olds, old)
	}
	// 长的先换：短的路径可能是长的路径的前缀
	sort.Slice(olds, func(left, right int) bool {
		if len(olds[left]) != len(olds[right]) {
			return len(olds[left]) > len(olds[right])
		}
		return olds[left] < olds[right]
	})
	text := err.Error()
	rewritten := text
	for _, old := range olds {
		rewritten = strings.ReplaceAll(rewritten, old, replacements[old])
	}
	if rewritten == text {
		return err
	}
	return &pathlessError{text: rewritten, err: err}
}

// collectErrorPaths 收集错误链（含 errors.Join 的各分支）里 *fs.PathError 与 *os.LinkError 的绝对路径及其显示形式
func collectErrorPaths(err error, roots []string, into map[string]string) {
	for err != nil {
		switch typed := err.(type) {
		case *fs.PathError:
			addErrorPath(typed.Path, roots, into)
		case *os.LinkError:
			addErrorPath(typed.Old, roots, into)
			addErrorPath(typed.New, roots, into)
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, inner := range joined.Unwrap() {
				collectErrorPaths(inner, roots, into)
			}
			return
		}
		err = errors.Unwrap(err)
	}
}

// addErrorPath 记下一个要改写的绝对路径：在 roots 之一下面时写成“该目录名/相对路径”，否则见 ShortPath
func addErrorPath(path string, roots []string, into map[string]string) {
	if !filepath.IsAbs(path) {
		return
	}
	cleaned := filepath.Clean(path)
	for _, root := range roots {
		if relative, err := filepath.Rel(root, cleaned); err == nil && relative != ".." &&
			!strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			into[path] = filepath.ToSlash(filepath.Join(filepath.Base(root), relative))
			return
		}
	}
	into[path] = ShortPath(path)
}

// ShortPath 返回日志与错误文案里显示的路径：只留最后两级（上级目录名/文件名，斜杠分隔），不带服务器上的绝对路径
func ShortPath(path string) string {
	cleaned := filepath.Clean(path)
	base := filepath.Base(cleaned)
	parent := filepath.Dir(cleaned)
	if parent == cleaned || filepath.Dir(parent) == parent {
		return base
	}
	return filepath.Base(parent) + "/" + base
}

// EnsureDir 创建目录（含上级目录，权限 0700；每新建一级就同步它的上级目录，新目录的目录项落盘：之后写进去的账户包与移进来的目录掉电后
// 不会连同这一级一起丢失）。已经存在、权限宽于 0700（组或其他人有任何权限）时改为 0700 并返回 repaired 为真，调用方据此写一行 WARN；
// 不是目录时报错
func EnsureDir(path string) (repaired bool, err error) {
	defer func() { err = Pathless(err) }()
	if err := makeDirSynced(path); err != nil {
		return false, fmt.Errorf("创建目录: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("读取目录: %w", err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%s 不是目录", filepath.Base(path))
	}
	if !permissionsEnforced || info.Mode().Perm()&^dirMode == 0 {
		return false, nil
	}
	if err := os.Chmod(path, dirMode); err != nil {
		return false, fmt.Errorf("修正目录权限: %w", err)
	}
	return true, nil
}

// makeDirSynced 建好 path 与缺的各级上级目录（0700），每新建一级就同步它的上级目录；已经存在的（是不是目录由调用方判断）什么也不做
func makeDirSynced(path string) error {
	path = filepath.Clean(path)
	if _, err := os.Lstat(path); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	parent := filepath.Dir(path)
	if parent != path {
		if err := makeDirSynced(parent); err != nil {
			return err
		}
	}
	if err := os.Mkdir(path, dirMode); err != nil {
		if errors.Is(err, fs.ErrExist) {
			// 同时被建好了
			return nil
		}
		return err
	}
	return syncDirFunc(parent)
}

// CheckFileMode 校验已有的文件：不是普通文件（目录、符号链接、设备等）时报错；权限宽于 0600（含可执行位或组、其他人的任何权限）时
// 改为 0600 并返回 repaired 为真
func CheckFileMode(path string) (repaired bool, err error) {
	defer func() { err = Pathless(err) }()
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s 不是普通文件", filepath.Base(path))
	}
	if !permissionsEnforced || info.Mode().Perm()&^fileMode == 0 {
		return false, nil
	}
	if err := os.Chmod(path, fileMode); err != nil {
		return false, fmt.Errorf("修正文件权限: %w", err)
	}
	return true, nil
}

// WriteFileAtomic 原子写入文件（0600）：同目录唯一临时文件 → 写入 → fsync → 关闭 → 改名替换目标 → fsync 所在目录。
// 所在目录必须已经存在（由 EnsureDir 建好）；任何一步失败时目标保持原样、临时文件删除
func WriteFileAtomic(path string, data []byte) (err error) {
	defer func() { err = Pathless(err) }()
	directory := filepath.Dir(path)
	temporary, err := os.CreateTemp(directory, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	name := temporary.Name()
	defer os.Remove(name)
	if err := temporary.Chmod(fileMode); err != nil {
		temporary.Close()
		return fmt.Errorf("设置文件权限: %w", err)
	}
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return fmt.Errorf("写入临时文件: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("同步临时文件: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("关闭临时文件: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("替换 %s: %w", filepath.Base(path), err)
	}
	return SyncDir(directory)
}

// ReadJSON 读取 JSON 文件到 value：文件不存在时 exists 为假、不报错；存在但读不出或解析失败时 exists 为真并返回错误
// （调用方不能把损坏的文件当成空表覆盖掉）
func ReadJSON(path string, value any) (exists bool, err error) {
	defer func() { err = Pathless(err) }()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("读取 %s: %w", filepath.Base(path), err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		return true, fmt.Errorf("解析 %s: %w", filepath.Base(path), err)
	}
	return true, nil
}

// encodeIndented 把 value 编码为缩进两格、末尾换行的 JSON：集群目录里的表都这样写，便于人工查看与比对
func encodeIndented(value any) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// MoveDir 把目录 source 移到 target（target 的上级目录必须已经存在）：target 已经存在时返回 ErrTargetExists、什么也不动。
// 先改名（同一文件系统内原子完成），之后同步两边的上级目录；跨设备（EXDEV）时改为复制（见 moveAcrossDevices）：只复制普通文件与目录
// （跳过 skip 为真的相对路径，以及符号链接、设备文件、管道等），文件 0600、逐个 fsync，目录 0700。copied 为是否走了复制。
// 返回 nil 或 *MovedError（见 Moved）时移动已经完成；其余错误时没有移动：源目录原样，复制好的目标已删掉（删不掉时留在 target，
// 由调用方按残留处理）。错误文案不带服务器上的绝对路径（见 Pathless）
func MoveDir(source, target string, skip func(rel string) bool) (copied bool, err error) {
	defer func() { err = Pathless(err) }()
	info, err := os.Lstat(source)
	if err != nil {
		return false, fmt.Errorf("读取源目录: %w", err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%s 不是目录", filepath.Base(source))
	}
	if _, err := os.Lstat(target); err == nil {
		return false, ErrTargetExists
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("读取目标: %w", err)
	}
	err = renameFunc(source, target)
	if err == nil {
		if err := syncParents(source, target); err != nil {
			// 改名已经完成：按移动成功返回，由调用方记一行 WARN
			return false, &MovedError{Err: fmt.Errorf("%w: %w", ErrNotDurable, err)}
		}
		return false, nil
	}
	if !isCrossDevice(err) {
		if errors.Is(err, fs.ErrExist) {
			return false, ErrTargetExists
		}
		return false, fmt.Errorf("移动目录: %w", err)
	}
	return true, moveAcrossDevices(source, target, skip)
}

// moveAcrossDevices 为 MoveDir 的跨设备分支：复制到 target 同目录的临时目录 .tmp-*、全部同步后改名为 target 并同步上级目录；再把源目录在
// 它的上级目录里改名为点开头的隐藏名（MovedAsidePrefix，同一文件系统内原子完成）并同步，最后删除隐藏目录。源目录在开始删除之前就不再以
// 原名存在：删除中途被强杀（docker stop 超时、OOM、宕机），留下的是目录扫描与启动载入都跳过的隐藏目录（RemoveMovedAside 清理），不会是
// 原名下缺文件、仍会被载入的账户目录。复制、改名到位或改名隐藏失败时删掉复制好的目标、源目录原样，按没有移动返回；隐藏之后同步失败时
// 先不删隐藏目录（改名可能还没落盘，掉电后源目录会回到原名，删掉一半就成了缺文件的账户目录）
func moveAcrossDevices(source, target string, skip func(rel string) bool) error {
	if err := copyDirAside(source, target, skip); err != nil {
		return err
	}
	hidden, err := hideMovedSource(source)
	if err != nil {
		return errors.Join(fmt.Errorf("隐藏已复制的源目录: %w", err), discardCopy(target))
	}
	if err := syncDirFunc(filepath.Dir(source)); err != nil {
		return &MovedError{Err: fmt.Errorf("%w: %w", ErrNotDurable, err)}
	}
	if err := removeAllFunc(hidden); err != nil {
		return &MovedError{Err: fmt.Errorf("%w: %w", ErrSourceRemains, err)}
	}
	return nil
}

// hideMovedSource 把已经复制到位的源目录在同一上级目录里改名为 MovedAsidePrefix + 原名（最多 64 字节）+ "-" + 随机串，返回新路径
func hideMovedSource(source string) (string, error) {
	parent := filepath.Dir(source)
	label := filepath.Base(source)
	if len(label) > movedAsideLabelBytes {
		cut := movedAsideLabelBytes
		for cut > 0 && !utf8.RuneStart(label[cut]) {
			cut--
		}
		label = label[:cut]
	}
	for range 10 {
		var random [8]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", err
		}
		hidden := filepath.Join(parent, MovedAsidePrefix+label+"-"+hex.EncodeToString(random[:]))
		if _, err := os.Lstat(hidden); err == nil {
			continue
		}
		if err := renameFunc(source, hidden); err != nil {
			return "", err
		}
		return hidden, nil
	}
	return "", errors.New("隐藏名重名过多")
}

// discardCopy 删除跨设备复制好、却没能完成移动的目标（源目录还在原名下），之后同步目标的上级目录
func discardCopy(target string) error {
	if err := removeAllFunc(target); err != nil {
		return fmt.Errorf("删除复制好的目标: %w", err)
	}
	return syncDirFunc(filepath.Dir(target))
}

// RemoveMovedAside 删除 parent 下跨设备移动留下的隐藏目录（MovedAsidePrefix 开头：源目录已经复制到目标、隐藏起来之后没有删干净，内容在目标里
// 都有），返回删掉的个数；parent 不存在时什么也不做。调用方保证此刻没有进行中的跨设备移动（集群内核的操作逐次进行）
func RemoveMovedAside(parent string) (removed int, err error) {
	defer func() { err = Pathless(err) }()
	entries, err := os.ReadDir(parent)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("读取目录: %w", err)
	}
	var errs []error
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), MovedAsidePrefix) {
			continue
		}
		if err := removeAllFunc(filepath.Join(parent, entry.Name())); err != nil {
			errs = append(errs, fmt.Errorf("删除跨设备移动留下的隐藏目录: %w", err))
			continue
		}
		removed++
	}
	if removed > 0 {
		errs = append(errs, syncDirFunc(parent))
	}
	return removed, errors.Join(errs...)
}

// syncParents 同步移动前后的上级目录（同一个时只同步一次）
func syncParents(source, target string) error {
	from, to := filepath.Dir(source), filepath.Dir(target)
	if err := syncDirFunc(to); err != nil {
		return err
	}
	if from == to {
		return nil
	}
	return syncDirFunc(from)
}

// copyDirAside 为跨设备移动的复制：复制到 target 同目录的临时目录，全部同步后改名为 target 并同步上级目录。任何一步失败（含改名到位之后
// 同步上级目录失败：掉电后目标可能回到临时名，源目录却已删除）都删掉临时目录或复制好的目标，source 不动
func copyDirAside(source, target string, skip func(rel string) bool) (err error) {
	parent := filepath.Dir(target)
	temporary, err := os.MkdirTemp(parent, ".tmp-"+filepath.Base(target)+"-*")
	if err != nil {
		return fmt.Errorf("创建临时目录: %w", err)
	}
	defer func() {
		if err != nil {
			removeAllFunc(temporary)
		}
	}()
	if err := os.Chmod(temporary, dirMode); err != nil {
		return fmt.Errorf("设置目录权限: %w", err)
	}
	directories := []string{temporary}
	err = filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if skip != nil && skip(filepath.ToSlash(rel)) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		destination := filepath.Join(temporary, rel)
		switch {
		case entry.IsDir():
			if err := os.Mkdir(destination, dirMode); err != nil {
				return err
			}
			directories = append(directories, destination)
			return nil
		case entry.Type().IsRegular():
			return copyRegularFile(path, destination)
		default:
			// 符号链接、设备文件、管道与套接字不复制
			return nil
		}
	})
	if err != nil {
		return fmt.Errorf("复制目录: %w", err)
	}
	// 子目录先于上级目录同步：上级目录同步时它的目录项都已落盘
	sort.Sort(sort.Reverse(sort.StringSlice(directories)))
	for _, directory := range directories {
		if err := syncDirFunc(directory); err != nil {
			return err
		}
	}
	if err := renameFunc(temporary, target); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return ErrTargetExists
		}
		return fmt.Errorf("移动复制好的目录: %w", err)
	}
	if err := syncDirFunc(parent); err != nil {
		return errors.Join(fmt.Errorf("同步目录: %w", err), removeAllFunc(target))
	}
	return nil
}

// copyRegularFile 复制一个普通文件（目标 0600、不能已经存在），写完 fsync，保留修改时间
func copyRegularFile(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s 在复制时不再是普通文件", filepath.Base(source))
	}
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(output, input); err != nil {
		output.Close()
		return err
	}
	if err := output.Sync(); err != nil {
		output.Close()
		return err
	}
	if err := output.Close(); err != nil {
		return err
	}
	return os.Chtimes(destination, info.ModTime(), info.ModTime())
}
