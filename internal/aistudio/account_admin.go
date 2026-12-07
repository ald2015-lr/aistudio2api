package aistudio

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/gofrs/flock"
)

// ErrAccountExists 表示同一邮箱的账户目录已经存在（浏览器添加账户时）：已有账户要用重新登录，Chrome 导入的账户可以就地重新导入
var ErrAccountExists = errors.New("账户已存在")

// AccountDirectoryLeftoverError 表示新建账户时同一邮箱的路径已经存在、却不是完整的账户：目录里没有 account.json 与 storage-state.json、
// 只有别的文件，或只有其中一个（不完整的账户目录：目录扫描要两个都在才载入，见 app 的 accountFilesSettled，它永远载入不了），或同名的
// 不是目录。不自动删除（可能是外部同步到一半的账户目录），说明里列出残留项，由管理员确认不再需要后手工删除再添加；管理接口按 409 返回
// （见 clearAccountDirectory）
type AccountDirectoryLeftoverError struct {
	ID        string
	Directory string
	// Entries 为目录里的文件与子目录名（按名称排序）
	Entries []string
	// Missing 为不完整的账户目录缺的那个账户文件（account.json 或 storage-state.json，另一个在）；两个都没有时为空
	Missing string
	// NotDirectory 为同名的不是目录（普通文件、符号链接等）
	NotDirectory bool
}

// accountLeftoverShown 为说明里最多列出的残留项个数
const accountLeftoverShown = 5

func (e *AccountDirectoryLeftoverError) Error() string {
	if e.NotDirectory {
		return fmt.Sprintf("账户目录位置被占用: %s（%s 不是目录，是文件或符号链接），没有添加：确认不再需要后手工删除它，再重新添加", e.ID, e.Directory)
	}
	shown := e.Entries[:min(len(e.Entries), accountLeftoverShown)]
	list := strings.Join(shown, "、")
	if len(e.Entries) > len(shown) {
		list += fmt.Sprintf(" 等 %d 项", len(e.Entries))
	}
	if e.Missing != "" {
		present, origin := accountConfigName, "（旧版本在账户目录被删除后写回配置，会留下只有 account.json 的目录）"
		if e.Missing == accountConfigName {
			present, origin = storageStateName, ""
		}
		return fmt.Sprintf("账户目录不完整: %s（%s 里有 %s、没有 %s，目录扫描载入不了它；目录里有 %s），没有添加："+
			"多半是删除账户后留下的残留%s，或外部同步还没完成；外部同步没完成时稍后再试，否则确认不再需要后手工删除这个目录，再重新添加",
			e.ID, e.Directory, present, e.Missing, list, origin)
	}
	return fmt.Sprintf("账户目录已存在但不是完整的账户: %s（%s 里没有 account.json 与 storage-state.json，只有 %s），没有添加："+
		"多半是删除账户后留下的残留，或外部同步还没完成；确认不再需要后手工删除这个目录，再重新添加", e.ID, e.Directory, list)
}

// HTTPStatus 管理接口按 409 返回
func (e *AccountDirectoryLeftoverError) HTTPStatus() int {
	return http.StatusConflict
}

// ErrorCode 返回管理接口的错误码
func (e *AccountDirectoryLeftoverError) ErrorCode() string {
	return "account_directory_leftover"
}

// AccountTransition 为管理页启停账户之后的后台收尾阶段（见 app 的 setAccountEnabled），空字符串表示没有收尾
type AccountTransition string

const (
	// AccountDraining 为账户已停用，正在等进行中的请求与账户上的其他操作（登录、验证、目录同步、Worker 启动等）结束，之后关闭 Worker
	AccountDraining AccountTransition = "draining"
	// AccountClosing 为账户已停用，正在关闭 Worker：停用收尾取得独占租约、开始关闭时设上；账户状态里 draining 而已没有要等的请求与
	// 独占操作时也按它显示（见 accountStatusLocked）
	AccountClosing AccountTransition = "closing"
	// AccountSyncing 为账户已启用，正在合并模型目录（没有目录时同步一次）
	AccountSyncing AccountTransition = "syncing"
)

// accountDirectoryComplete 判断以邮箱命名的账户目录已经是一个完整的账户：account.json 与认证文件都在，目录扫描能载入它（已在账户池的
// 账户也是这样）。只有其中一个的不完整目录、空目录与只有其他残留的目录不算，交给 clearAccountDirectory 处理：原先有其中一个就按已存在的
// 账户报 ErrAccountExists，管理端提示“目录扫描会自动载入它”，而目录扫描要两个文件都在才载入，旧版本留下的只有 account.json 的目录
// 一直挡着同一邮箱重新添加
func accountDirectoryComplete(directory string) bool {
	return fileExists(filepath.Join(directory, accountConfigName)) && fileExists(filepath.Join(directory, storageStateName))
}

// accountDirectoryStepHook 只在测试里赋值（默认 nil，生产路径只多一次判空）：新建账户处理同名路径时，在读取目录（"readdir"）、删除空目录
// （"remove"）与把临时目录改名到位（"rename"）之前以这一步的名称调用。测试借它在检查与这几步之间确定地换掉同名路径（同一邮箱并发新建的
// 另一方删掉空目录并改名到位、外部同步写进了文件、换成了文件等），不靠负载与运气
var accountDirectoryStepHook func(step string)

// clearAccountDirectory 处理新建账户时已经存在、却不是完整账户的同名路径（Create 开头已确认 accountDirectoryComplete 为假；改名失败后
// 也用它重新判断，见 renameAccountDirectory）。多半是删除账户之后被迟到的写入建了回来（账户文件现在都不再建目录，见
// atomicWriteExistingDirFile；旧版本的 SaveConfig 会留下只有 account.json 的目录），或外部同步（rsync 整体替换）还没完成。不存在时什么
// 也不做；空目录删掉，之后照常新建（只删空目录，见 removeEmptyAccountDirectory）；目录里有东西、或同名的不是目录时返回
// AccountDirectoryLeftoverError，不删除，只有 account.json 与认证文件其中一个时在 Missing 写明缺的那个；检查之后两个都写好了（外部同步
// 刚好完成）时按已存在的账户报 ErrAccountExists（规则见 inspectAccountDirectory）。原先这几种情形都到最后改名时才失败，报的是“保存账户
// 目录: rename …: file exists”（os.Rename 不覆盖已有的目录，空目录也一样），有其中一个文件时报 ErrAccountExists。
// 删除失败多半是检查之后同名路径变了：同一邮箱并发新建的另一方删掉了这个空目录、把建好的账户改名到位（删除报 directory not empty），
// 外部同步写进了文件，或换成了文件、符号链接（删除报 not a directory）。这时按此刻的状态用同一套规则重新判断一次：完整的账户报
// ErrAccountExists，残留报 AccountDirectoryLeftoverError，已经不在时照常新建，仍是空目录才是删除本身失败、报错。原先删除失败一律报
// “删除空的账户目录: remove …: directory not empty”（带服务器上的绝对路径），并发新建的输家偶尔拿不到 ErrAccountExists 或 ErrAccountLeased
func clearAccountDirectory(id string, directory string) error {
	empty, err := inspectAccountDirectory(id, directory)
	if err != nil || !empty {
		return err
	}
	if accountDirectoryStepHook != nil {
		accountDirectoryStepHook("remove")
	}
	removeErr := removeEmptyAccountDirectory(directory)
	if removeErr == nil || errors.Is(removeErr, fs.ErrNotExist) {
		return nil
	}
	if empty, err := inspectAccountDirectory(id, directory); err != nil || !empty {
		return err
	}
	return fmt.Errorf("删除空的账户目录: %w", removeErr)
}

// inspectAccountDirectory 判断新建账户时同名路径此刻的状态，开头的检查与删除、改名失败后的重新判断都用这一份规则：不存在返回
// (false, nil)，照常新建；空目录返回 (true, nil)，由调用方删掉后照常新建；account.json 与认证文件都在时返回 ErrAccountExists；同名的
// 不是目录、目录里有别的东西或只有其中一个账户文件时返回 AccountDirectoryLeftoverError；读取失败时返回错误
func inspectAccountDirectory(id string, directory string) (bool, error) {
	for attempt := 1; ; attempt++ {
		info, err := os.Lstat(directory)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("读取账户目录: %w", err)
		}
		if !info.IsDir() {
			return false, &AccountDirectoryLeftoverError{ID: id, Directory: directory, NotDirectory: true}
		}
		if accountDirectoryStepHook != nil {
			accountDirectoryStepHook("readdir")
		}
		entries, err := os.ReadDir(directory)
		if errors.Is(err, fs.ErrNotExist) {
			// Lstat 之后目录被删掉了（同一邮箱并发新建时另一方删掉了这个空目录，或外部同步、手工删除）：与 Lstat 时就不存在一样照常新建，
			// 之后由发布租约与改名的检查决定谁建成。原先报“读取账户目录: readdirent …: no such file or directory”（带服务器上的绝对路径），
			// 并发新建的输家拿不到 ErrAccountExists 或 ErrAccountLeased，本来能照常新建的也失败
			return false, nil
		}
		if err != nil && attempt == 1 {
			// Lstat 之后同名路径被换成了文件等（读取报 not a directory）：从 Lstat 起重新判断一次，按同名的不是目录报残留；再失败才是
			// 读取本身出错。原先报“读取账户目录: open …: not a directory”（带服务器上的绝对路径）
			continue
		}
		if err != nil {
			return false, fmt.Errorf("读取账户目录: %w", err)
		}
		if len(entries) == 0 {
			return true, nil
		}
		names := make([]string, len(entries))
		for index, entry := range entries {
			names[index] = entry.Name()
		}
		leftover := &AccountDirectoryLeftoverError{ID: id, Directory: directory, Entries: names}
		switch config, storage := fileExists(filepath.Join(directory, accountConfigName)), fileExists(filepath.Join(directory, storageStateName)); {
		case config && storage:
			return false, fmt.Errorf("%w: %s", ErrAccountExists, id)
		case config:
			leftover.Missing = storageStateName
		case storage:
			leftover.Missing = accountConfigName
		}
		return false, leftover
	}
}

// removeEmptyAccountDirectory 只删除空目录（rmdir）：检查之后目录里又写进了东西时报 directory not empty，同名的被换成了文件或符号链接时
// 报 not a directory，都不删除，由调用方重新判断。原先用 os.Remove，它先按文件删除，检查之后同名的被换成了文件时会把文件删掉、照常新建
func removeEmptyAccountDirectory(directory string) error {
	for {
		err := syscall.Rmdir(directory)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EINTR) {
			return &fs.PathError{Op: "remove", Path: directory, Err: err}
		}
	}
}

// renameAccountDirectory 把写好的临时目录改名为以邮箱命名的账户目录（调用方持有发布租约）。改名失败多半是检查之后同名路径又有了东西：
// 同一邮箱并发新建的另一方改名完成、已归还发布租约，外部同步刚好完成或写到一半，空的残留目录被建了回来，或换成了文件（os.Rename 不覆盖
// 已有的目录，空目录也一样）。这时按 clearAccountDirectory 同一套规则重新判断：完整的账户报 ErrAccountExists，残留报
// AccountDirectoryLeftoverError，空目录删掉、已经不在时再改名一次，仍然失败才报“保存账户目录”。原先只认出完整的账户，其余一律报
// “保存账户目录: rename …: file exists”（换成文件时是 not a directory），带服务器上的绝对路径
func renameAccountDirectory(id string, temporary string, directory string) error {
	for attempt := 1; ; attempt++ {
		if accountDirectoryStepHook != nil {
			accountDirectoryStepHook("rename")
		}
		err := os.Rename(temporary, directory)
		if err == nil {
			return nil
		}
		if clearErr := clearAccountDirectory(id, directory); clearErr != nil {
			return clearErr
		}
		if attempt == 2 {
			return fmt.Errorf("保存账户目录: %w", err)
		}
	}
}

// SetEnabled 不取租约，立即把账户的启用状态写回 account.json 并在账户池生效（管理页启停账户，见 app 的 setAccountEnabled）：
// 停用后不再发出新的生成租约，进行中的请求照常结束；启用后按登录 Cookie 推导状态（与 SaveConfig 相同）。
// 只改 Enabled 一个字段（代理、语言、时区不变），与 SaveConfig 一样持有 storageMu，两者互斥。
// 写 account.json 要持有账户文件锁（跨进程，与租约同一把）：账户有租约时本进程已经持有；空闲时临时取得、写完归还，
// 另一个进程（或仍在运行的上一代生成服务）持有时不写、返回 ErrAccountLeased。账户目录已被删除时返回 ErrAccountNotFound，
// 不会因写文件重新创建目录。返回账户与是否有变化（已经是目标状态时不写文件）
func (p *AccountPool) SetEnabled(accountID string, enabled bool) (*Account, bool, error) {
	if p == nil {
		return nil, false, ErrAccountNotFound
	}
	accountID = strings.TrimSpace(accountID)
	p.mu.Lock()
	account := p.byID[accountID]
	p.mu.Unlock()
	if account == nil {
		return nil, false, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	p.mu.Lock()
	if p.byID[accountID] != account {
		p.mu.Unlock()
		return nil, false, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	value := account.Config
	if value.Enabled == enabled {
		p.mu.Unlock()
		return account, false, nil
	}
	value.Enabled = enabled
	var fileLock *flock.Flock
	if account.ConfigPath != "" && account.leaseLock == nil {
		lock, _, err := acquireAccountFileLease(account.StoragePath)
		if errors.Is(err, errAccountLeaseBusy) {
			p.mu.Unlock()
			return nil, false, fmt.Errorf("%w: %s", ErrAccountLeased, accountID)
		}
		if err != nil {
			p.mu.Unlock()
			return nil, false, err
		}
		fileLock = lock
	}
	p.mu.Unlock()
	var err error
	if account.ConfigPath != "" {
		err = validatePersistentAccountFiles(account)
		if err == nil {
			err = writeAccountConfig(account.ConfigPath, value)
		}
	}
	if fileLock != nil {
		err = errors.Join(err, fileLock.Unlock())
	}
	if err != nil {
		return nil, false, err
	}
	p.mu.Lock()
	wasDisabled := account.State == AccountDisabled
	// 只写 Enabled 字段：持有租约的路径（日志、Worker 配置）会不加 p.mu 读取 Config 的其他字段
	account.Config.Enabled = enabled
	if !enabled {
		account.State = AccountDisabled
		account.stateMessage = ""
	} else if wasDisabled {
		account.State = initialAccountState(account.Config, account.StorageState)
		account.stateMessage = ""
	}
	// 启用状态影响模型可用通道的统计与候选资格（与 SaveConfig 相同）
	p.eligibilityVersion++
	p.accountChangedLocked(account)
	p.notifyLocked()
	p.mu.Unlock()
	return account, true, nil
}

// SetTransition 记录账户启停的后台收尾阶段（空字符串为收尾结束），账户列表随即显示；账户已不在账户池时返回 false
func (p *AccountPool) SetTransition(accountID string, transition AccountTransition) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return false
	}
	if account.transition != transition {
		account.transition = transition
		p.refreshStatusEntryLocked(account)
	}
	return true
}
