package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// 多服务器（集群）的入口守卫（见 docs/cluster.md §5.3、docs/cluster-plan.md §5）：任何机器都只载入归属表里属于自己、并且 epoch 匹配的
// 账户目录。C1 只有钩子与节点侧的判定（clusterKernel，见 cluster_accounts.go），没有接入集群模式，守卫恒为 nil：
//   - 目录扫描：新出现的账户目录载入之前问守卫（account_watch.go 的 scan → admitClusterDirectory）；
//   - 装配前预处理：buildRuntimeGeneration 在 newRuntime 之前把不归本机的目录移进暂存（prepareAuthRoot），runtime.go 不必改动；
//   - 管理接口（浏览器添加、Chrome 导入、删除）由 C2～C4 接入。
//
// 守卫为 nil 时两个钩子什么也不做、不读任何目录、不写日志，扫描与装配与原来逐字节一致。点开头的子目录（.staging、.incoming、.leases 等）
// 本来就不会被扫描与载入（aistudio 的 DiscoverDirectories，N8）。暂存目录在账户目录下的 .staging/<目录名>.<UTC 时间>/（0700），由主控决定
// 提交还是丢弃（C2 起）

// entryDecision 为入口守卫对一个账户目录的判定
type entryDecision int

const (
	entryAllow  entryDecision = iota // 照常载入（与单机相同）
	entryStage                       // 移进 auth/.staging，不载入
	entrySkip                        // 本轮跳过（正在迁入，还没载入完）
	entryAttach                      // 按迁入补完载入（不按重新导入清除旧判定）
)

// clusterEntryGate 为入口守卫：集群模式关闭时为 nil（扫描与装配照旧）。节点侧的实现是 clusterKernel（按本机的 epoch 表），主控侧由 C2 实现
type clusterEntryGate interface {
	// AdmitStartup 为装配前预处理对账户目录的判定：entryStage 移进暂存，其余照常载入
	AdmitStartup(accountID string) entryDecision
	// AdmitScan 为目录扫描对新出现（不在账户池）的账户目录的判定
	AdmitScan(accountID string) entryDecision
	// AuthRoot 返回守卫管辖的账户目录（单个目录，绝对路径）：暂存目录在它下面的 .staging
	AuthRoot() string
	// CompleteAttach 按迁入补完载入账户目录（entryAttach），返回是否载入了：迁入、迁出或认领正在进行时不等，返回 false 留到下一轮
	CompleteAttach(ctx context.Context, admin *runtimeAdmin, accountID, directory string) (bool, error)
}

// clusterGateSlot 包一层入口守卫，存进 runtimeAdmin.entryGate（atomic.Pointer 要具体类型）
type clusterGateSlot struct {
	gate clusterEntryGate
}

// clusterGate 返回当前生成服务的入口守卫；集群模式关闭时为 nil。方法对 nil 安全
func (admin *runtimeAdmin) clusterGate() clusterEntryGate {
	if admin == nil {
		return nil
	}
	if slot := admin.entryGate.Load(); slot != nil {
		return slot.gate
	}
	return nil
}

// setClusterGate 设置入口守卫（装配之后由 buildRuntimeGeneration 调用）；gate 为 nil 时什么也不做
func (admin *runtimeAdmin) setClusterGate(gate clusterEntryGate) {
	if admin == nil || gate == nil {
		return
	}
	admin.entryGate.Store(&clusterGateSlot{gate: gate})
}

// clearClusterGate 去掉入口守卫（关闭主控模式时与换上实例时按当前模式重新判定，见 cluster_switch.go）：之后的扫描与删除照单机处理
func (admin *runtimeAdmin) clearClusterGate() {
	if admin != nil {
		admin.entryGate.Store(nil)
	}
}

// admitClusterDirectory 为目录扫描的入口守卫（gate 不为 nil 时，载入新出现、已经写完的账户目录之前调用）：admitted 为真时照常载入
// （entryAllow）；其余在这里处理完返回假——entryStage 移进暂存并写一行 WARN，entrySkip 本轮跳过，entryAttach 按迁入补完载入（attached 为真时
// 载入了，扫描结束时合并刷新模型快照）。暂存或补完失败时与导入失败一样按目录只记一次 WARN，下一轮再试
func (watcher *accountWatcher) admitClusterDirectory(
	ctx context.Context, gate clusterEntryGate, accountID, directory string, now time.Time,
) (admitted bool, attached bool) {
	switch gate.AdmitScan(accountID) {
	case entryAllow:
		return true, false
	case entryStage:
		staged, err := stageDirectory(gate.AuthRoot(), directory, now)
		if !cluster.Moved(err) {
			watcher.report(directory, fmt.Sprintf(
				"集群：暂存不归本机的账户目录失败 | 目录=%s | 错误=%s", filepath.Base(directory), clusterGateErrorText(gate, err),
			))
			return false, false
		}
		delete(watcher.failures, directory)
		watcher.admin.requests.log("auth", "WARN", stagedMessage(accountID, gate.AuthRoot(), staged))
		if err != nil {
			watcher.admin.requests.log("auth", "WARN", fmt.Sprintf(
				"集群：账户目录已暂存，收尾没有完成 | 账户=%s | 错误=%s", accountID, clusterGateErrorText(gate, err),
			))
		}
		return false, false
	case entryAttach:
		attached, err := gate.CompleteAttach(ctx, watcher.admin, accountID, directory)
		if err != nil {
			watcher.reportImportFailure(directory, cluster.Pathless(err, gate.AuthRoot()))
			return false, false
		}
		if attached {
			delete(watcher.failures, directory)
		}
		return false, attached
	default:
		return false, false
	}
}

// clusterGateErrorText 返回入口守卫写进日志的错误文案：不带服务器上的绝对路径（账户目录下的写成账户目录名开头，见 cluster.Pathless）
func clusterGateErrorText(gate clusterEntryGate, err error) string {
	return strings.TrimSpace(cluster.Pathless(err, gate.AuthRoot()).Error())
}

// stagedMessage 返回“账户目录已暂存”的那一行日志：目录写成账户目录名开头的相对路径，不带服务器上的绝对路径
func stagedMessage(accountID, authRoot, staged string) string {
	shown := filepath.Base(staged)
	if relative, err := filepath.Rel(authRoot, staged); err == nil {
		shown = filepath.ToSlash(filepath.Join(filepath.Base(authRoot), relative))
	}
	return fmt.Sprintf("集群：账户目录未分配给本机，已暂存 | 账户=%s | 目录=%s", accountID, shown)
}

// stageDirectory 把账户目录 directory（必须是 authRoot 下一级、不是点开头的子目录）移进 authRoot/.staging/<目录名>.<UTC 时间>/（暂存目录
// 0700；同一秒重名时加 -2、-3……），返回新路径。同一文件系统内是改名，不会覆盖已有的目录；返回 nil 或 *cluster.MovedError（改名已经完成，
// 之后同步目录失败，见 cluster.Moved）时已经暂存、返回新路径，其余错误时原目录不动
func stageDirectory(authRoot, directory string, now time.Time) (string, error) {
	root, err := filepath.Abs(authRoot)
	if err != nil {
		return "", fmt.Errorf("解析账户目录: %w", err)
	}
	source, err := filepath.Abs(directory)
	if err != nil {
		return "", fmt.Errorf("解析账户目录: %w", err)
	}
	if filepath.Dir(source) != root || strings.HasPrefix(filepath.Base(source), ".") {
		return "", fmt.Errorf("%s 不是账户目录下一级的账户目录", filepath.Base(source))
	}
	staging := filepath.Join(root, clusterStagingDir)
	if _, err := cluster.EnsureDir(staging); err != nil {
		return "", err
	}
	base := filepath.Base(source) + "." + now.UTC().Format("20060102T150405Z")
	for attempt := 1; attempt <= 100; attempt++ {
		name := base
		if attempt > 1 {
			name += "-" + strconv.Itoa(attempt)
		}
		target := filepath.Join(staging, name)
		_, err := cluster.MoveDir(source, target, nil)
		if errors.Is(err, cluster.ErrTargetExists) {
			continue
		}
		if !cluster.Moved(err) {
			return "", err
		}
		return target, err
	}
	return "", errors.New("暂存目录重名过多")
}

// prepareAuthRoot 为装配前预处理（buildRuntimeGeneration 在 newRuntime 之前调用）：gate 为 nil（集群模式关闭）时什么也不做、不读任何
// 目录。否则账户目录（AISTUDIO_AUTH_STATES，必须是守卫管辖的那个单个目录）里守卫判为 entryStage 的账户目录移进暂存、各写一行 WARN，
// newRuntime 载入的就只有归本机的账户。识别账户目录的规则与载入相同（DiscoverDirectories：点开头的子目录不算）。暂存失败时返回错误、
// 不装配：宁可这一代起不来，也不载入不归本机的账户
func prepareAuthRoot(authStates string, gate clusterEntryGate, log func(level, message string)) error {
	if gate == nil {
		return nil
	}
	root, err := clusterAuthRoot(authStates)
	if err != nil {
		return err
	}
	if root != gate.AuthRoot() {
		return errors.New("集群：账户目录与入口守卫管辖的目录不一致")
	}
	directories, err := aistudio.NewAccountStore(root).DiscoverDirectories()
	if err != nil {
		return cluster.Pathless(fmt.Errorf("集群：装配前扫描账户目录失败: %w", err), root)
	}
	now := time.Now()
	for _, directory := range directories {
		accountID := filepath.Base(directory)
		if gate.AdmitStartup(accountID) != entryStage {
			continue
		}
		staged, err := stageDirectory(root, directory, now)
		if !cluster.Moved(err) {
			return cluster.Pathless(fmt.Errorf("集群：暂存不归本机的账户目录 %s 失败: %w", accountID, err), root)
		}
		if log != nil {
			log("WARN", stagedMessage(accountID, root, staged))
			if err != nil {
				log("WARN", fmt.Sprintf(
					"集群：账户目录已暂存，收尾没有完成 | 账户=%s | 错误=%s", accountID, strings.TrimSpace(cluster.Pathless(err, root).Error()),
				))
			}
		}
	}
	return nil
}

// clusterAuthRoot 校验集群模式的账户目录（N18）：AISTUDIO_AUTH_STATES 必须是单个目录——不能是逗号分隔的多个路径、单个认证文件，也不能
// 本身就是一个账户目录（里面直接有 account.json 或认证文件）——迁入的改名、迁出与暂存都在这一个目录里进行。返回绝对路径；目录还不存在时
// 照样返回（第一次迁入时建好）
func clusterAuthRoot(authStates string) (string, error) {
	var paths []string
	for _, value := range strings.Split(authStates, ",") {
		if value = strings.TrimSpace(value); value != "" {
			paths = append(paths, value)
		}
	}
	switch len(paths) {
	case 0:
		return "", errors.New("集群模式需要账户目录（AISTUDIO_AUTH_STATES）")
	case 1:
	default:
		return "", errors.New("集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录，不能是逗号分隔的多个路径")
	}
	root, err := filepath.Abs(paths[0])
	if err != nil {
		return "", fmt.Errorf("解析账户目录: %w", err)
	}
	info, err := os.Stat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return root, nil
	case err != nil:
		return "", cluster.Pathless(fmt.Errorf("读取账户目录: %w", err))
	case !info.IsDir():
		return "", errors.New("集群模式要求账户目录（AISTUDIO_AUTH_STATES）是目录，不能是单个认证文件")
	}
	for _, path := range []string{filepath.Join(root, "account.json"), aistudio.StorageStatePath(root)} {
		if _, err := os.Lstat(path); err == nil {
			return "", errors.New("集群模式要求账户目录（AISTUDIO_AUTH_STATES）是放各账户目录的上级目录，它本身就是一个账户目录")
		}
	}
	return root, nil
}
