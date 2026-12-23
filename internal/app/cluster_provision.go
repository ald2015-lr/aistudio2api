package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 主控的装机（C3，§0.8 的 16 步、D18）：添加服务器与重试各起一个 provisionRun，在节点管理的协程里依次跑各步（fleet.Runner：每一步
// 开始、结束都原子写 nodes/<id>/provision.json 并发 cluster 事件）。provisionRun 拥有这一次的 root 或 sudo 密码（cluster.SecretBytes：
// verify-key 成功之后、任何失败或取消时清零，从不比一次装机活得久，§0.9 第 1 项）、打码器（密码、节点令牌、API Key、管理令牌与主控
// 配置里的代理凭据，D54）、登录之后的 root 会话、解析好的预检结果与程序包。全部跑完时节点记录改为就绪、写 L35、审计
// node.provision ok；某一步失败时记录改为装机失败、写 L34、审计 node.provision error <类别>。节点管理停止（关闭主控模式、进程退出）时
// 正在跑的一步记为被中断（Runner 看 ctx），之后在服务器页重试

const (
	// clusterLoginTimeout 为密码登录（含读主控地址与 sudo 探测）的期限
	clusterLoginTimeout = 15 * time.Second
	// clusterVerifyTimeout 为 verify-key（新连接加分发器的 status）的期限
	clusterVerifyTimeout = 30 * time.Second
	// clusterStartDeadline 为 start 之后等节点程序活着并正常回应的期限（D18：Camoufox 的下载最长 30 分钟）
	clusterStartDeadline = 35 * time.Minute
	// clusterStartNotAlive 为 start 之后连续几次查不到进程就提前失败
	clusterStartNotAlive = 3
	// clusterProxyCheckTimeout 为代理检查（节点的 POST /api/proxy/test）的期限
	clusterProxyCheckTimeout = 3 * time.Minute
	// clusterNodeBodyLimit 为节点管理接口回答的上限（D53）
	clusterNodeBodyLimit = 4 << 20
	// clusterRTTWarn 为预检往返时间的警告线
	clusterRTTWarn = 50 * time.Millisecond
	// clusterNodeIdentityVersion 为 node.json 的格式版本（cluster.NodeIdentity.Validate 核对）
	clusterNodeIdentityVersion = 1
	// clusterRootMarkerLimit 为 root 装机脚本输出里留着解析的 @@ 标记行数
	clusterRootMarkerLimit = 256
)

var (
	// clusterAdminTokenPattern 为 read-admin-token 读到的管理令牌（D53，与节点的 validAdminToken 相同：再要求偶数长度）
	clusterAdminTokenPattern = regexp.MustCompile(`^[0-9a-fA-F]{32,128}$`)
	// clusterLaunchEnvPattern 为 write-launch-env 的取值（与分发器的规则相同）
	clusterLaunchEnvPattern = regexp.MustCompile(`^[A-Za-z0-9_./+-]{1,64}$`)
	// clusterWantLocalePattern 为 root 装机脚本要生成的语言环境（与 fleet 的规则相同）
	clusterWantLocalePattern = regexp.MustCompile(`^(?:[A-Za-z]{2,3}_[A-Z]{2}|C)\.(?:UTF-8|utf8)$`)
	// clusterFontPackagePattern 为额外安装的字体包名
	clusterFontPackagePattern = regexp.MustCompile(`^fonts-[a-z0-9][a-z0-9.+-]*$`)
)

// clusterMaxExtraFonts 为 root 装机脚本额外安装的字体包个数上限（与 fleet 的相同）
const clusterMaxExtraFonts = 50

// provisionStepIndex 返回装机步骤的序号（从 0 起）
func provisionStepIndex(name string) int {
	return slices.IndexFunc(fleet.Steps(), func(info fleet.StepInfo) bool { return info.Name == name })
}

// provisionRun 为一次装机（添加或重试）
type provisionRun struct {
	fleet *clusterFleet
	node  *fleetNode
	id    string
	key   *fleet.ControllerKey
	// secret 为 root 或 sudo 密码（不要 root 的重试为 nil）：verify-key 成功之后、失败或取消时清零
	secret *cluster.SecretBytes
	// redactor 为写进步骤输出、错误与日志之前的打码器（D54）
	redactor *cluster.Redactor
	// reauth 为重新授权（D63）：预检不查端口，沿用记录里的节点端口
	reauth  bool
	started time.Time

	// root 为登录之后的 root 会话（root-setup 之后关闭）；preflight 为解析好的预检结果
	root      *fleet.RootSession
	preflight *fleet.Preflight
	// source 与 sourceNotes 为程序包的来源（第一次用时取）
	source      *fleet.BundleSource
	sourceNotes []string
	// conn 为装机后半程到节点的连接（aistudio、主控密钥；bundle 起用，装机结束时关闭）
	conn *fleet.NodeConn
	// controllerCfg 为主控的配置（config.Load(.env)：文件加进程环境变量，没有命令行覆盖，D9；第一次用时读）
	controllerCfg *config.Config
}

// startProvision 起一个装机协程（调用方持有 begin 的预约与 node.op，协程结束时放开 node.op）：从第 from 步起跑，secret 为拿走的密码
// （不要 root 时为 nil）。协程的收尾顺序：写记录、日志与审计（complete、fail，这时密码还在打码器里）→ 关闭连接、清零密码 → 放开操作锁
// → 把操作记为结束、发 cluster 事件、叫醒轮询协程。页面与测试看到“结束”时操作锁已经放开，马上重试不会撞上 409 cluster_node_busy；
// finishOp 按指针比较，放锁之后新的操作先换上时不会被它盖掉
func (f *clusterFleet) startProvision(node *fleetNode, secret *cluster.SecretBytes, progress fleet.Progress, from int, reauth bool,
	key *fleet.ControllerKey) {
	op := &clusterNodeOp{name: clusterOpProvision, state: clusterOpRunning, started: f.now()}
	node.opState.Store(op)
	run := &provisionRun{fleet: f, node: node, id: node.id, key: key, secret: secret, reauth: reauth, started: f.now()}
	run.redactor = f.newRedactor(secret, node.secrets.Load())
	started := f.goReserved(func(ctx context.Context) {
		state, reason := run.execute(ctx, progress, from)
		node.op.Unlock()
		node.finishOp(op, state, reason)
		f.publishNodeEvent(run.id, "provision")
		node.wake()
	})
	if !started {
		secret.Wipe()
		node.op.Unlock()
		node.finishOp(op, clusterOpFailed, fleet.InterruptedText)
	}
}

// newRedactor 返回装机的打码器：密码、节点的三个秘密与主控配置里的代理凭据（D54）
func (f *clusterFleet) newRedactor(secret *cluster.SecretBytes, secrets *cluster.NodeSecrets) *cluster.Redactor {
	redactor := &cluster.Redactor{}
	redactor.AddSecret(secret)
	if secrets != nil {
		redactor.AddText(secrets.NodeToken())
		redactor.AddText(secrets.APIKey())
		redactor.AddText(secrets.AdminToken())
	}
	if manager := f.controller.manager; manager != nil {
		if cfg, err := config.Load(manager.configPath); err == nil {
			addProxySecrets(redactor, cfg)
		}
	}
	return redactor
}

// addProxySecrets 把配置里代理的账号与密码登记进打码器（PROXY 与 IP 池地址的 用户名:密码；号池写法与 URL 写法都按规范化之后的
// URL 取）。规范化之后的 URL 里账号密码是百分号编码过的（@ → %40、# → %23、空格 → %20 等）：编码的写法与解码之后的原文都登记
// （各种转义写法由打码器从这两份算出，D54）
func addProxySecrets(redactor *cluster.Redactor, cfg config.Config) {
	for _, value := range []string{cfg.Proxy, cfg.ProxyPool.URL} {
		if strings.TrimSpace(value) == "" {
			continue
		}
		normalized, err := config.NormalizeProxy(value)
		if err != nil {
			normalized = value
		}
		user, password, ok := proxyUserinfo(normalized)
		if !ok {
			continue
		}
		pairs := [][2]string{{user, password}}
		// 与 url.Parse 的 Username、Password 解码相同（+ 不当空格）；不用 url.Parse 是因为 IP 池地址的占位符（{} 等）过不了它的
		// userinfo 检查
		decodedUser, userErr := url.PathUnescape(user)
		decodedPassword, passwordErr := url.PathUnescape(password)
		if userErr == nil && passwordErr == nil {
			pairs = append(pairs, [2]string{decodedUser, decodedPassword})
		}
		for _, pair := range pairs {
			redactor.AddText(pair[0])
			redactor.AddText(pair[1])
			if pair[0] != "" && pair[1] != "" {
				redactor.AddText(pair[0] + ":" + pair[1])
			}
		}
	}
}

// proxyUserinfo 取 scheme://用户名:密码@host:port 的用户名与密码（按最后一个 @ 拆分，与 config 的写法相同）
func proxyUserinfo(value string) (user, password string, ok bool) {
	_, rest, found := strings.Cut(value, "://")
	if !found {
		return "", "", false
	}
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return "", "", false
	}
	user, password, _ = strings.Cut(rest[:at], ":")
	return user, password, user != "" || password != ""
}

// roots 返回去掉绝对路径用的目录（runtime/cluster、程序目录与 .env 所在的目录）
func (f *clusterFleet) roots() []string {
	var roots []string
	for _, dir := range []string{f.dir, filepath.Dir(filepath.Dir(f.dir))} {
		if absolute, err := filepath.Abs(dir); err == nil {
			roots = append(roots, absolute)
		}
	}
	if f.bundleSource != nil {
		roots = append(roots, f.bundleSource.Dir)
	}
	return roots
}

// execute 跑装机（协程里）：Runner 从第 from 步跑到最后，全部完成时收尾（complete），失败或被中断时 fail；返回操作的结束状态与失败的
// 原因（打过码）。返回之前（complete、fail 之后）关闭 root 会话与到节点的连接、清零密码
func (run *provisionRun) execute(ctx context.Context, progress fleet.Progress, from int) (state, reason string) {
	f := run.fleet
	defer run.secret.Wipe()
	defer run.close()
	runner := &fleet.Runner{
		Path: f.provisionPath(run.id), Redactor: run.redactor, Now: f.now, Roots: f.roots(), Steps: run.steps(),
		OnChange: func(fleet.Progress) { f.publishNodeEvent(run.id, "provision") },
	}
	if err := runner.Run(ctx, &progress, from); err != nil {
		return clusterOpFailed, run.fail(progress, err)
	}
	run.complete()
	return clusterOpDone, ""
}

// close 关闭 root 会话与到节点的连接（可以重复调用）
func (run *provisionRun) close() {
	if run.root != nil {
		_ = run.root.Close()
		run.root = nil
	}
	if run.conn != nil {
		_ = run.conn.Close()
		run.conn = nil
	}
}

// complete 为装机全部完成：记录改为就绪、写 L35（用时、容量）、审计 node.provision ok（操作的结束、cluster 事件与叫醒轮询协程由
// startProvision 的协程在放开操作锁之后做）
func (run *provisionRun) complete() {
	f := run.fleet
	_ = f.controller.updateNodeRecord(run.id, func(record *cluster.NodeRecord) bool {
		record.State = cluster.NodeRecordReady
		return true
	})
	record, _ := f.controller.nodeRecord(run.id)
	var host *cluster.HostStats
	if status := run.node.live.snapshot().Status; status != nil {
		host = status.Host
	}
	capacity, _ := nodeCapacity(record, host, f.currentSettings().capacity)
	seconds := int(f.now().Sub(run.started).Round(time.Second) / time.Second)
	f.controller.logLine("INFO", clusterLogProvisionDone(record.Name, seconds, capacity))
	f.appendAudit(fleet.Entry{Action: "node.provision", Node: run.id, Result: "ok"})
}

// fail 为装机失败（含被中断）：记录改为装机失败、写 L34（步骤与打过码的原因）、审计 node.provision error <类别>，返回打过码的原因
// （这时密码还没清零、仍在打码器里；清零由 execute、操作的结束与 cluster 事件由 startProvision 的协程做）
func (run *provisionRun) fail(progress fleet.Progress, err error) string {
	f := run.fleet
	category, reason := fleet.CategoryInternal, err.Error()
	var stepErr *fleet.StepError
	if errors.As(err, &stepErr) {
		category, reason = stepErr.Category, stepErr.Text
	}
	step := fleet.StepProbe
	if _, failed, ok := progress.FirstFailed(); ok {
		step = failed.Name
	}
	_ = f.controller.updateNodeRecord(run.id, func(record *cluster.NodeRecord) bool {
		if record.State != cluster.NodeRecordProvisioning {
			return false
		}
		record.State = cluster.NodeRecordProvisionFailed
		return true
	})
	record, _ := f.controller.nodeRecord(run.id)
	reason = clusterLogField(run.redactor.RedactString(reason))
	f.controller.logLine("WARN", clusterLogProvisionFailed(record.Name, step, reason))
	f.appendAudit(fleet.Entry{Action: "node.provision", Node: run.id, Result: "error", Code: category})
	return reason
}

// clusterLogField 让写进日志一段的文字不带换行与 |（日志按 | 分段）
func clusterLogField(text string) string {
	return strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "|", "｜").Replace(text)
}

// steps 返回各步的实现（§0.8）：每一步之前先调用只给测试的 provisionHook（可以在里面等，ctx 结束时这一步按被中断记）
func (run *provisionRun) steps() map[string]fleet.StepFunc {
	steps := map[string]fleet.StepFunc{
		fleet.StepProbe:          run.stepProbe,
		fleet.StepLogin:          run.stepLogin,
		fleet.StepPreflight:      run.stepPreflight,
		fleet.StepRootSetup:      run.stepRootSetup,
		fleet.StepVerifyKey:      run.stepVerifyKey,
		fleet.StepBundle:         run.stepBundle,
		fleet.StepWriteEnv:       run.stepWriteEnv,
		fleet.StepWriteNodeJSON:  run.stepWriteNodeJSON,
		fleet.StepWriteLaunchEnv: run.stepWriteLaunchEnv,
		fleet.StepEnable:         run.stepEnable,
		fleet.StepStart:          run.stepStart,
		fleet.StepCheckDeps:      run.stepCheckDeps,
		fleet.StepReadAdminToken: run.stepReadAdminToken,
		fleet.StepConnect:        run.stepConnect,
		fleet.StepProxyCheck:     run.stepProxyCheck,
		fleet.StepEnvParity:      run.stepEnvParity,
	}
	for name, step := range steps {
		steps[name] = func(ctx context.Context, sc *fleet.StepContext) error {
			if hook := run.fleet.provisionHook; hook != nil {
				hook(ctx, run, name)
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return step(ctx, sc)
		}
	}
	return steps
}

// record 返回节点现在的记录（不在了时为内部错误）
func (run *provisionRun) record() (cluster.NodeRecord, error) {
	record, ok := run.fleet.controller.nodeRecord(run.id)
	if !ok {
		return cluster.NodeRecord{}, &fleet.StepError{Category: fleet.CategoryInternal, Text: "节点记录不在了"}
	}
	return record, nil
}

// update 改节点记录（写不进去时为内部错误）
func (run *provisionRun) update(fn func(*cluster.NodeRecord)) error {
	err := run.fleet.controller.updateNodeRecord(run.id, func(record *cluster.NodeRecord) bool {
		fn(record)
		return true
	})
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryInternal, Text: "节点记录写不进去：" + clusterErrorText(err, run.fleet.dir)}
	}
	return nil
}

// addr 返回节点 sshd 的 host:port
func clusterRecordAddr(record cluster.NodeRecord) string {
	return net.JoinHostPort(record.Host, strconv.Itoa(record.SSHPort))
}

// stepError 返回带类别的步骤失败：SSH 这一层认得的错误按 fleet.ErrorCategory，其余按 fallback；原因为错误的全文（Runner 去掉绝对路径、
// 打码）
func stepError(err error, fallback string) error {
	var typed *fleet.StepError
	if errors.As(err, &typed) {
		return err
	}
	category := fleet.ErrorCategory(err)
	if category == "" {
		category = fallback
	}
	return &fleet.StepError{Category: category, Text: err.Error()}
}

// stepProbe 为第 1 步：主机密钥在添加（或重新确认指纹）时已经确认并钉进 known_hosts，这里什么也不做
func (run *provisionRun) stepProbe(_ context.Context, sc *fleet.StepContext) error {
	sc.Note("主机密钥已在添加时确认并钉进 known_hosts")
	return nil
}

// stepLogin 为第 2 步：用密码登录（键盘交互作为退路，主机密钥严格比对登记的算法，15 秒），以登录用户读出主控在节点上看到的地址
// （D58，记进记录的 controller_ip），非 root 再探测 sudo（D56）
func (run *provisionRun) stepLogin(ctx context.Context, sc *fleet.StepContext) error {
	f := run.fleet
	record, err := run.record()
	if err != nil {
		return err
	}
	if run.secret.Empty() {
		return &fleet.StepError{Category: fleet.CategoryAuthFailed, Text: "这一步要用 root 密码，请重试时重新输入"}
	}
	callback, err := f.knownHosts.Callback()
	if err != nil {
		return stepError(err, fleet.CategoryInternal)
	}
	algorithms := fleet.HostKeyAlgorithmsFor(record.KeyType)
	if len(algorithms) == 0 {
		return &fleet.StepError{Category: fleet.CategoryInternal, Text: "登记的主机密钥类型不认识"}
	}
	if run.root != nil {
		_ = run.root.Close()
		run.root = nil
	}
	loginCtx, cancel := context.WithTimeout(ctx, clusterLoginTimeout)
	defer cancel()
	root, err := fleet.DialRoot(loginCtx, f.targetDialer(), clusterRecordAddr(record), record.LoginUser, run.secret, callback, algorithms)
	if err != nil {
		return stepError(err, fleet.CategoryNetwork)
	}
	run.root = root
	fmt.Fprintf(sc.Output, "已登录，取得 root 的方式：%s\n", root.Mode())
	ip := root.ClientIP()
	return run.update(func(record *cluster.NodeRecord) { record.ControllerIP = ip })
}

// bundleSource 返回程序包的来源（只给测试的 bundleSource，否则按正在运行的程序，D23、D24）
func (run *provisionRun) bundleSource() (fleet.BundleSource, error) {
	if run.source != nil {
		return *run.source, nil
	}
	if source := run.fleet.bundleSource; source != nil {
		run.source = source
		return *source, nil
	}
	source, notes, err := fleet.DefaultBundleSource()
	if err != nil {
		return fleet.BundleSource{}, &fleet.StepError{Category: fleet.CategoryBundle, Text: err.Error()}
	}
	run.source, run.sourceNotes = &source, notes
	return source, nil
}

// wantNodePort 返回节点要用的端口（只给测试的 nodePort，否则为 2048）
func (f *clusterFleet) wantNodePort() int {
	if f.nodePort > 0 {
		return f.nodePort
	}
	return fleet.DefaultNodePort
}

// capWriter 收下要解析的输出（至多 limit 字节，D53）：超过时记下并调用 overflow（结束会话），之后的丢弃
type capWriter struct {
	limit    int
	buffer   bytes.Buffer
	exceeded bool
	overflow func()
	mu       sync.Mutex
}

func (w *capWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.exceeded {
		return len(data), nil
	}
	if w.buffer.Len()+len(data) > w.limit {
		w.exceeded = true
		if w.overflow != nil {
			w.overflow()
		}
		return len(data), nil
	}
	w.buffer.Write(data)
	return len(data), nil
}

// result 返回收下的输出与是否超过上限
func (w *capWriter) result() ([]byte, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Clone(w.buffer.Bytes()), w.exceeded
}

// stepPreflight 为第 3 步：渲染预检脚本（只读）以 root 执行，输出至多 64 KiB，解析并按主控的要求检查（附录 C：架构、系统、磁盘、
// glibc、端口、sshd、universe、安装目录与上级目录、节点用户、主控地址），警告记进这一步，致命的让这一步失败；10 次保活往返的中位数
// 超过 50 ms 时警告。记录记下节点的架构、系统、glibc、核数、内存、节点端口、authorized_keys 的位置与安装目录的状态（删除时用），容量
// 太小时警告
func (run *provisionRun) stepPreflight(ctx context.Context, sc *fleet.StepContext) error {
	f := run.fleet
	if run.root == nil {
		return &fleet.StepError{Category: fleet.CategoryInternal, Text: "还没有登录节点，请重试"}
	}
	record, err := run.record()
	if err != nil {
		return err
	}
	source, err := run.bundleSource()
	if err != nil {
		return err
	}
	required, static, err := fleet.RequiredGLIBC(source.Binary)
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryBundle, Text: "读不出要下发的程序需要的 glibc：" + err.Error()}
	}
	wantPort, skipPort := f.wantNodePort(), false
	if run.reauth && record.NodePort > 0 {
		wantPort, skipPort = record.NodePort, true
	}
	script, err := fleet.RenderPreflight(fleet.PreflightParams{
		InstallDir: record.InstallDir, NodeUser: fleet.DefaultNodeUser, WantPort: wantPort, ClientIP: record.ControllerIP,
		SkipPortCheck: skipPort, Test: f.testHooks,
	})
	if err != nil {
		return stepError(err, fleet.CategoryInternal)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stdout := &capWriter{limit: fleet.DefaultCaptureLimit, overflow: cancel}
	exit, runErr := run.root.Run(runCtx, script, stdout, sc.Output)
	out, exceeded := stdout.result()
	if exceeded {
		return &fleet.StepError{Category: fleet.CategoryDispatcher, Text: fleet.ErrOutputTooLong.Error()}
	}
	if runErr != nil {
		return stepError(runErr, fleet.CategoryNetwork)
	}
	p, err := fleet.ParsePreflight(out)
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryPreflight, Text: fmt.Sprintf("%s（退出码 %d）", err.Error(), exit)}
	}
	policy := fleet.PreflightPolicy{
		ControllerArch: fleet.UnameArch(runtime.GOARCH), RequiredGLIBC: required, Static: static, InstallDir: record.InstallDir,
		NodeUser: fleet.DefaultNodeUser, ControllerID: f.controller.controllerID(), WantPort: wantPort, SkipPortCheck: skipPort,
	}
	fatal, warnings := p.Check(policy)
	for _, warning := range warnings {
		sc.Warn(warning)
	}
	if rtt, err := run.root.KeepaliveRTT(ctx, 10); err == nil {
		fmt.Fprintf(sc.Output, "往返时间（10 次保活的中位数）：%d ms\n", rtt.Milliseconds())
		if rtt > clusterRTTWarn {
			sc.Warn(fmt.Sprintf("主控到节点的往返时间 %d ms，超过 50 ms", rtt.Milliseconds()))
		}
	} else if ctx.Err() == nil {
		sc.Warn("测不出主控到节点的往返时间")
	}
	if len(fatal) > 0 {
		return &fleet.StepError{Category: fleet.CategoryPreflight, Text: strings.Join(fatal, "；")}
	}
	keys, _ := p.AuthorizedKeysPath(record.InstallDir, fleet.DefaultNodeUser)
	nodePort := p.NodePort(policy)
	err = run.update(func(record *cluster.NodeRecord) {
		record.Arch, record.OS, record.GLIBC = p.Arch, p.OSID+" "+p.OSVersion, p.GLIBC
		if p.NProc > 0 {
			record.CPUs = p.NProc
		}
		if p.MemTotalKB > 0 {
			record.MemTotalMB = p.MemTotalKB / 1024
		}
		record.NodePort = nodePort
		record.AuthorizedKeys = strings.TrimPrefix(keys, record.InstallDir+"/")
		record.InstallDirState = p.InstallDirState
	})
	if err != nil {
		return err
	}
	record, err = run.record()
	if err != nil {
		return err
	}
	if capacity, tooSmall := nodeCapacity(record, nil, f.currentSettings().capacity); tooSmall {
		sc.Warn("节点容量 " + strconv.Itoa(capacity) + " 太小：各号池的 Worker 上限只能各为 1")
	}
	run.preflight = &p
	return nil
}

// markerWriter 把输出原样交给 next，同时留下 @@ 开头的标记行（root 装机脚本的 @@STEP 与 @@NOTE，至多 256 行）
type markerWriter struct {
	next    io.Writer
	partial []byte
	markers bytes.Buffer
	count   int
}

func (w *markerWriter) Write(data []byte) (int, error) {
	for _, b := range data {
		if b != '\n' {
			if len(w.partial) < 2048 {
				w.partial = append(w.partial, b)
			}
			continue
		}
		w.keep()
	}
	if w.next != nil {
		_, _ = w.next.Write(data)
	}
	return len(data), nil
}

// keep 留下一行（是 @@ 标记时）
func (w *markerWriter) keep() {
	if bytes.HasPrefix(w.partial, []byte("@@")) && w.count < clusterRootMarkerLimit {
		w.markers.Write(w.partial)
		w.markers.WriteByte('\n')
		w.count++
	}
	w.partial = w.partial[:0]
}

// stepRootSetup 为第 4 步：渲染 root 装机脚本（附录 B：额外的字体包为主控有、节点没有的 fonts-*，语言环境为主控的 LANG，主控密钥行带
// from=<主控地址>（勾了“主控的公网 IP 会变”时不带，D52），安装目录的状态取自预检）以 root 执行；输出里的 @@NOTE 记为警告，看到
// key-installed 就记下 key_installed（之后的子步骤失败也是，D26）；退出码不为 0 或没有走到 done 时失败（root_script）。跑完记下
// root_setup_done 并关闭 root 会话
func (run *provisionRun) stepRootSetup(ctx context.Context, sc *fleet.StepContext) error {
	f := run.fleet
	if run.root == nil || run.preflight == nil {
		return &fleet.StepError{Category: fleet.CategoryInternal, Text: "还没有登录与预检，请重试"}
	}
	record, err := run.record()
	if err != nil {
		return err
	}
	fromIP := ""
	if record.RestrictFrom {
		fromIP = record.ControllerIP
	}
	keyLine := fleet.RestrictedKeyLine(run.key, record.NodePort, fromIP)
	if keyLine == "" {
		return &fleet.StepError{Category: fleet.CategoryInternal, Text: "生成主控密钥行失败（节点端口或主控地址不对）"}
	}
	keys, ok := run.preflight.AuthorizedKeysPath(record.InstallDir, fleet.DefaultNodeUser)
	if !ok {
		return &fleet.StepError{Category: fleet.CategoryPreflight, Text: "sshd 的 AuthorizedKeysFile 不在安装目录下"}
	}
	wantLocale := os.Getenv("LANG")
	if !clusterWantLocalePattern.MatchString(wantLocale) {
		wantLocale = ""
	}
	script, err := fleet.RenderRootSetup(fleet.RootSetupParams{
		InstallDir: record.InstallDir, NodeUser: fleet.DefaultNodeUser, InstallDirState: run.preflight.InstallDirState,
		NodePort: record.NodePort, SSHPort: record.SSHPort, ControllerID: f.controller.controllerID(), KeyLine: keyLine,
		AuthorizedKeysPath: keys, WantLocale: wantLocale, ExtraFonts: run.extraFonts(ctx, sc, *run.preflight),
		DisableRootPassword: record.DisableRootPasswordLogin, UFWControllerOnly: record.UFWControllerOnly,
		ControllerIP: record.ControllerIP, Test: f.testHooks,
	})
	if err != nil {
		return stepError(err, fleet.CategoryInternal)
	}
	markers := &markerWriter{next: sc.Output}
	exit, runErr := run.root.Run(ctx, script, markers, sc.Output.NewStream())
	markers.keep()
	report := fleet.ParseRootSetupOutput(markers.markers.Bytes())
	if report.KeyInstalled() {
		if err := run.update(func(record *cluster.NodeRecord) { record.KeyInstalled = true }); err != nil {
			return err
		}
	}
	for _, note := range report.Notes {
		sc.Warn(note)
	}
	if runErr != nil {
		return stepError(runErr, fleet.CategoryNetwork)
	}
	if failure := report.Failure(exit); failure != nil {
		return failure
	}
	if err := run.update(func(record *cluster.NodeRecord) { record.RootSetupDone = true }); err != nil {
		return err
	}
	_ = run.root.Close()
	run.root = nil
	return nil
}

// extraFonts 返回 root 装机脚本额外安装的字体包：主控本机装了、节点没有的 fonts-*（至多 50 个）；主控本机读不出时为空（警告）
func (run *provisionRun) extraFonts(ctx context.Context, sc *fleet.StepContext, p fleet.Preflight) []string {
	local, err := run.localParity(ctx)
	if err != nil {
		sc.Warn("读不出主控本机的字体包，不额外安装字体：" + err.Error())
		return nil
	}
	have := make(map[string]bool, len(p.FontPackages))
	for _, entry := range p.FontPackages {
		name, _, _ := strings.Cut(entry, "=")
		have[name] = true
	}
	var fonts []string
	for _, entry := range local.FontPackages {
		name, _, _ := strings.Cut(entry, "=")
		if have[name] || !clusterFontPackagePattern.MatchString(name) || slices.Contains(fonts, name) {
			continue
		}
		if len(fonts) >= clusterMaxExtraFonts {
			sc.Warn("主控的字体包超过 50 个，只额外安装前 50 个")
			break
		}
		fonts = append(fonts, name)
	}
	return fonts
}

// localParity 返回主控本机的环境事实（parity.sh 在程序目录跑；只给测试的 parityLocal 代替它），格式同 check-deps
func (run *provisionRun) localParity(ctx context.Context) (fleet.CheckDeps, error) {
	f := run.fleet
	var out []byte
	var err error
	if f.parityLocal != nil {
		out, err = f.parityLocal(ctx)
	} else {
		source, sourceErr := run.bundleSource()
		if sourceErr != nil {
			return fleet.CheckDeps{}, sourceErr
		}
		parityCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		command := exec.CommandContext(parityCtx, "bash", "-s", source.Dir)
		command.Stdin = bytes.NewReader(fleet.ParityScript())
		stdout := &capWriter{limit: fleet.DefaultCaptureLimit}
		command.Stdout = stdout
		err = command.Run()
		var exceeded bool
		out, exceeded = stdout.result()
		if exceeded {
			err = fleet.ErrOutputTooLong
		}
	}
	if err != nil {
		return fleet.CheckDeps{}, cluster.Pathless(err)
	}
	return fleet.ParseCheckDeps(out)
}

// stepVerifyKey 为第 5 步：另开一条连接、以 aistudio 与主控密钥登录（严格比对主机密钥），执行分发器的 status（格式版本 1）；成功之后
// 立即清零密码（之后的步骤都不要 root）
func (run *provisionRun) stepVerifyKey(ctx context.Context, sc *fleet.StepContext) error {
	f := run.fleet
	record, err := run.record()
	if err != nil {
		return err
	}
	callback, err := f.knownHosts.Callback()
	if err != nil {
		return stepError(err, fleet.CategoryInternal)
	}
	verifyCtx, cancel := context.WithTimeout(ctx, clusterVerifyTimeout)
	defer cancel()
	status, err := fleet.VerifyKey(verifyCtx, f.targetDialer(), clusterRecordAddr(record), run.key, callback,
		fleet.HostKeyAlgorithmsFor(record.KeyType))
	if err != nil {
		return stepError(err, fleet.CategoryNetwork)
	}
	fmt.Fprintf(sc.Output, "主控密钥可以登录，分发器的格式版本 %d\n", status.CtlVersion)
	run.secret.Wipe()
	return nil
}

// nodeConn 返回装机后半程到节点的连接（aistudio、主控密钥、严格的 known_hosts，D19、D20；第一次用时建）
func (run *provisionRun) nodeConn(ctx context.Context) (*fleet.NodeConn, error) {
	if run.conn != nil {
		return run.conn, nil
	}
	f := run.fleet
	record, err := run.record()
	if err != nil {
		return nil, err
	}
	callback, err := f.knownHosts.Callback()
	if err != nil {
		return nil, stepError(err, fleet.CategoryInternal)
	}
	dialCtx, cancel := context.WithTimeout(ctx, clusterDialTimeout)
	defer cancel()
	conn, err := fleet.Dial(dialCtx, fleet.ConnOptions{
		Addr: clusterRecordAddr(record), User: fleet.DefaultNodeUser, Signer: run.key.Signer, HostKeys: callback,
		HostKeyAlgorithms: fleet.HostKeyAlgorithmsFor(record.KeyType), NodePort: record.NodePort, Dialer: f.targetDialer(),
	})
	if err != nil {
		return nil, stepError(err, fleet.CategoryNetwork)
	}
	run.conn = conn
	return conn, nil
}

// exec 执行一个分发器命令（输出进这一步的输出）：退出码不为 0 时失败（类别 category）
func (run *provisionRun) exec(ctx context.Context, sc *fleet.StepContext, verb fleet.Verb, args []string, stdin io.Reader,
	category string) error {
	conn, err := run.nodeConn(ctx)
	if err != nil {
		return err
	}
	exit, err := conn.Exec(ctx, verb, args, stdin, sc.Output, sc.Output.NewStream())
	if err != nil {
		return stepError(err, fleet.CategoryNetwork)
	}
	if exit != 0 {
		return &fleet.StepError{Category: category, Text: fmt.Sprintf("分发器命令 %s 失败（退出码 %d）", verb, exit)}
	}
	return nil
}

// capture 执行一个要解析输出的分发器命令（至多 64 KiB，D53），退出码不为 0 时失败（dispatcher，说明带标准错误的第一行）
func (run *provisionRun) capture(ctx context.Context, verb fleet.Verb) ([]byte, error) {
	conn, err := run.nodeConn(ctx)
	if err != nil {
		return nil, err
	}
	result, err := conn.ExecCapture(ctx, verb, nil, nil, 0)
	if err != nil {
		return nil, stepError(err, fleet.CategoryNetwork)
	}
	if result.Exit != 0 {
		first, _, _ := strings.Cut(strings.TrimSpace(string(result.Stderr)), "\n")
		text := fmt.Sprintf("分发器命令 %s 失败（退出码 %d）", verb, result.Exit)
		if first = strings.TrimSpace(first); first != "" {
			text += "：" + cluster.CutChars(first, 300)
		}
		return nil, &fleet.StepError{Category: fleet.CategoryDispatcher, Text: text}
	}
	return result.Stdout, nil
}

// stepBundle 为第 6 步：生成（或从缓存复用）程序包（D24），经 install-bundle 上传（stdin），按上传的速度记下带宽
func (run *provisionRun) stepBundle(ctx context.Context, sc *fleet.StepContext) error {
	f := run.fleet
	source, err := run.bundleSource()
	if err != nil {
		return err
	}
	for _, note := range run.sourceNotes {
		fmt.Fprintln(sc.Output, note)
	}
	options := fleet.BundleOptions{GzipLevel: gzip.DefaultCompression}
	if f.bundleOptions != nil {
		options = *f.bundleOptions
	}
	bundle, err := fleet.BuildBundle(source, filepath.Join(f.dir, clusterBundlesDir), options, f.now)
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryBundle, Text: err.Error()}
	}
	fmt.Fprintln(sc.Output, bundle.BinaryOutputLine())
	file, err := os.Open(bundle.Path)
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryBundle, Text: "读不出程序包：" + cluster.Pathless(err, f.dir).Error()}
	}
	defer file.Close()
	began := time.Now()
	if err := run.exec(ctx, sc, fleet.VerbInstallBundle, []string{bundle.SHA256}, file, fleet.CategoryDispatcher); err != nil {
		return err
	}
	elapsed := time.Since(began)
	megabytes := float64(bundle.Size) / (1 << 20)
	if seconds := elapsed.Seconds(); seconds > 0 {
		sc.Note(fmt.Sprintf("上传 %.1f MB，用时 %.1f 秒，约 %.1f MB/s", megabytes, seconds, megabytes/seconds))
	}
	return run.update(func(record *cluster.NodeRecord) { record.BinarySHA256 = bundle.BinarySHA256 })
}

// controllerConfig 返回主控的配置（config.Load(.env)：文件加进程环境变量，没有命令行覆盖，D9）
func (run *provisionRun) controllerConfig() (config.Config, error) {
	if run.controllerCfg != nil {
		return *run.controllerCfg, nil
	}
	manager := run.fleet.controller.manager
	if manager == nil {
		return config.Config{}, &fleet.StepError{Category: fleet.CategoryEnvRender, Text: "读不出主控的配置"}
	}
	cfg, err := config.Load(manager.configPath)
	if err != nil {
		return config.Config{}, &fleet.StepError{Category: fleet.CategoryEnvRender, Text: "读不出主控的 .env：" + clusterErrorText(err)}
	}
	run.controllerCfg = &cfg
	return cfg, nil
}

// nodeSecrets 返回节点的秘密（内存里没有时读 secrets/nodes/<id>.json）
func (run *provisionRun) nodeSecrets() (cluster.NodeSecrets, error) {
	if secrets := run.node.secrets.Load(); secrets != nil && secrets.NodeToken() != "" {
		return *secrets, nil
	}
	if run.fleet.loadSecrets(run.node) {
		secrets := *run.node.secrets.Load()
		run.redactor.AddText(secrets.NodeToken())
		run.redactor.AddText(secrets.APIKey())
		run.redactor.AddText(secrets.AdminToken())
		return secrets, nil
	}
	return cluster.NodeSecrets{}, &fleet.StepError{Category: fleet.CategoryInternal, Text: "节点的秘密文件读不出来"}
}

// stepWriteEnv 为第 7 步：按主控的配置生成节点的 .env（nodeConfigFor，D9；严格的 RenderEnv：值里有换行或控制字符时失败并写出键名），
// 经 write-env 写进节点（stdin）
func (run *provisionRun) stepWriteEnv(ctx context.Context, sc *fleet.StepContext) error {
	cfg, err := run.controllerConfig()
	if err != nil {
		return err
	}
	record, err := run.record()
	if err != nil {
		return err
	}
	secrets, err := run.nodeSecrets()
	if err != nil {
		return err
	}
	nodeCfg, err := nodeConfigFor(cfg, record, secrets)
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryEnvRender, Text: "生成节点的配置失败：" + err.Error()}
	}
	data, err := nodeCfg.RenderEnv()
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryEnvRender, Text: err.Error()}
	}
	defer cluster.ZeroBytes(data)
	return run.exec(ctx, sc, fleet.VerbWriteEnv, nil, bytes.NewReader(data), fleet.CategoryDispatcher)
}

// stepWriteNodeJSON 为第 8 步：节点身份（节点 ID、主控 ID、节点令牌）校验之后经 write-node-json 写进节点（stdin）
func (run *provisionRun) stepWriteNodeJSON(ctx context.Context, sc *fleet.StepContext) error {
	secrets, err := run.nodeSecrets()
	if err != nil {
		return err
	}
	identity := cluster.NodeIdentity{Version: clusterNodeIdentityVersion, NodeID: run.id, ControllerID: run.fleet.controller.controllerID(),
		NodeToken: secrets.NodeToken(), CreatedAt: run.fleet.now().UTC()}
	if err := identity.Validate(); err != nil {
		return &fleet.StepError{Category: fleet.CategoryInternal, Text: err.Error()}
	}
	data, err := json.Marshal(identity)
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryInternal, Text: "编码节点身份失败"}
	}
	defer cluster.ZeroBytes(data)
	return run.exec(ctx, sc, fleet.VerbWriteNodeJSON, nil, bytes.NewReader(data), fleet.CategoryDispatcher)
}

// stepWriteLaunchEnv 为第 9 步：主控进程的 LANG、LC_ALL、TZ（设了的、写法合规的）经 write-launch-env 写进节点的 run/watchdog.conf
func (run *provisionRun) stepWriteLaunchEnv(ctx context.Context, sc *fleet.StepContext) error {
	var lines strings.Builder
	for _, key := range []string{"LANG", "LC_ALL", "TZ"} {
		value, ok := os.LookupEnv(key)
		if !ok || value == "" {
			continue
		}
		if !clusterLaunchEnvPattern.MatchString(value) {
			sc.Warn("主控进程的 " + key + " 写法不对，没有带到节点")
			continue
		}
		lines.WriteString(key + "=" + value + "\n")
	}
	return run.exec(ctx, sc, fleet.VerbWriteLaunchEnv, nil, strings.NewReader(lines.String()), fleet.CategoryDispatcher)
}

// stepEnable 为第 10 步：cluster-ctl enable（节点用户的 crontab）
func (run *provisionRun) stepEnable(ctx context.Context, sc *fleet.StepContext) error {
	return run.exec(ctx, sc, fleet.VerbEnable, nil, nil, fleet.CategoryDispatcher)
}

// stepStart 为第 11 步：cluster-ctl start，之后每个查询周期查一次 status，直到进程活着、/health 正常、node.json 在；35 分钟没有就绪时
// 失败（start_timeout），连续 3 次查不到进程时提前失败（start_failed；启动日志里有下载时说明在下载 Camoufox）
func (run *provisionRun) stepStart(ctx context.Context, sc *fleet.StepContext) error {
	f := run.fleet
	if err := run.exec(ctx, sc, fleet.VerbStart, nil, nil, fleet.CategoryStartFailed); err != nil {
		return err
	}
	deadline := f.now().Add(clusterStartDeadline)
	notAlive := 0
	for {
		out, err := run.capture(ctx, fleet.VerbStatus)
		if err != nil {
			return err
		}
		status, err := fleet.ParseCtlStatus(out)
		if err != nil {
			return stepError(err, fleet.CategoryDispatcher)
		}
		if status.Alive && status.Health && status.NodeJSON {
			fmt.Fprintln(sc.Output, "节点程序已启动")
			return nil
		}
		if status.Alive {
			notAlive = 0
		} else if notAlive++; notAlive >= clusterStartNotAlive {
			return &fleet.StepError{Category: fleet.CategoryStartFailed, Text: "节点程序没有运行起来（连续 3 次查不到进程）" +
				run.downloadHint(sc)}
		}
		if !f.now().Before(deadline) {
			return &fleet.StepError{Category: fleet.CategoryStartTimeout, Text: "35 分钟内节点程序没有就绪" + run.downloadHint(sc)}
		}
		timer := time.NewTimer(f.interval())
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// downloadHint 返回启动日志里有下载 Camoufox 时的说明（没有时为空）
func (run *provisionRun) downloadHint(sc *fleet.StepContext) string {
	for _, line := range sc.Output.Lines() {
		if strings.Contains(line, "下载") || strings.Contains(strings.ToLower(line), "download") {
			return "；启动日志显示在下载 Camoufox（节点要能访问 GitHub）"
		}
	}
	return ""
}

// stepCheckDeps 为第 12 步：cluster-ctl check-deps，Camoufox 缺系统库或符号版本时失败（deps_missing）；节点的 WAA 后端为 go 时跳过
func (run *provisionRun) stepCheckDeps(ctx context.Context, sc *fleet.StepContext) error {
	cfg, err := run.controllerConfig()
	if err != nil {
		return err
	}
	if cfg.WAABackend == config.WAABackendGo {
		return fleet.SkipStep("节点的 WAA 后端为 go，不需要 Camoufox 的系统库")
	}
	out, err := run.capture(ctx, fleet.VerbCheckDeps)
	if err != nil {
		return err
	}
	deps, err := fleet.ParseCheckDeps(out)
	if err != nil {
		return stepError(err, fleet.CategoryDispatcher)
	}
	if missing := append(slices.Clone(deps.Missing), deps.VersionsMissing...); len(missing) > 0 {
		return &fleet.StepError{Category: fleet.CategoryDepsMissing, Text: "Camoufox 缺少系统库：" + strings.Join(missing, "、")}
	}
	fmt.Fprintln(sc.Output, "Camoufox 需要的系统库都在")
	return nil
}

// stepReadAdminToken 为第 13 步：cluster-ctl read-admin-token，按 D53 校验（32–128 位十六进制、偶数长度）之后先登记进打码器，再写进
// secrets/nodes/<id>.json（原文从不进输出）
func (run *provisionRun) stepReadAdminToken(ctx context.Context, sc *fleet.StepContext) error {
	out, err := run.capture(ctx, fleet.VerbReadAdminToken)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(string(out))
	cluster.ZeroBytes(out)
	if !clusterAdminTokenPattern.MatchString(token) || len(token)%2 != 0 {
		return &fleet.StepError{Category: fleet.CategoryDispatcher, Text: "节点的管理令牌格式不对"}
	}
	run.redactor.AddText(token)
	secrets, err := run.nodeSecrets()
	if err != nil {
		return err
	}
	updated := cluster.NewNodeSecrets(secrets.NodeToken(), secrets.APIKey(), token)
	if err := run.fleet.writeSecrets(run.id, updated); err != nil {
		return &fleet.StepError{Category: fleet.CategoryInternal, Text: "节点秘密写不进去：" + clusterErrorText(err, run.fleet.dir)}
	}
	run.node.secrets.Store(&updated)
	fmt.Fprintln(sc.Output, "已读到节点的管理令牌")
	return nil
}

// stepConnect 为第 14 步：经连接池查询一次状态（主控 ID、协议版本，带节点令牌），要求节点 ID 相符、惰性且等认领、协议主版本为 1；时钟
// 偏差超过 2 秒时警告（D46）；下发浏览器 nice（node-settings，D10）并同步一次设置（cluster_sync.go；装完之后的第一次同步，节点的 .env
// 就是按主控的配置写的，正常时没有要改的），这两件失败只记为这一步的警告；之后交给轮询协程（还没有时启动，在等重新授权时叫它重新连接）
func (run *provisionRun) stepConnect(ctx context.Context, sc *fleet.StepContext) error {
	f := run.fleet
	if _, err := run.nodeSecrets(); err != nil {
		return err
	}
	conn, err := run.nodeConn(ctx)
	if err != nil {
		return err
	}
	poller := &clusterPoller{fleet: f, node: run.node, conn: clusterFleetConn{conn: conn}}
	status, sent, received, err := poller.fetchStatus(ctx)
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryNodeStatus, Text: err.Error()}
	}
	if bad := cluster.ValidateNodeStatusStrings(status); len(bad) > 0 {
		return &fleet.StepError{Category: fleet.CategoryNodeStatus, Text: "节点状态里有不合规的字段：" + strings.Join(bad, "、")}
	}
	switch {
	case status.NodeID != run.id:
		return &fleet.StepError{Category: fleet.CategoryNodeStatus, Text: clusterNodeIDMismatchText}
	case !cluster.ProtoCompatible(status.ClusterProto):
		return &fleet.StepError{Category: fleet.CategoryNodeStatus, Text: "节点的协议主版本不同（节点 " + status.ClusterProto + "，主控 " +
			cluster.ProtoVersion() + "）"}
	case status.State != cluster.NodeStateInert || status.InertReason != cluster.InertUnclaimed:
		return &fleet.StepError{Category: fleet.CategoryNodeStatus, Text: "节点不是等待认领的惰性节点：" + clusterInertReasonText(status)}
	}
	rtt := received.Sub(sent)
	skew := status.Time.Sub(sent.Add(rtt / 2))
	fmt.Fprintf(sc.Output, "节点已连上：惰性、等待认领，时钟偏差 %d ms\n", skew.Milliseconds())
	if absDuration(skew) > clusterSkewWarn {
		sc.Warn(fmt.Sprintf("节点时钟偏差 %d 秒", skewSeconds(skew)))
	}
	record, err := run.record()
	if err != nil {
		return err
	}
	transport := clusterFleetConn{conn: conn}
	nice := f.currentSettings().nice
	if err := f.deliverNice(ctx, run.node, record, transport, nice); err != nil {
		sc.Warn(err.Error())
	} else {
		fmt.Fprintf(sc.Output, "已下发浏览器优先级：nice=%d\n", nice)
	}
	synced := f.syncOne(ctx, run.node, record, transport, clusterSyncReasonConnect, run)
	switch {
	case !synced.OK:
		sc.Warn("设置同步失败：" + synced.Error)
	case len(synced.Changed) > 0:
		fmt.Fprintln(sc.Output, "已同步设置："+strings.Join(synced.Changed, "、"))
	default:
		fmt.Fprintln(sc.Output, "设置与主控一致，不用同步")
	}
	if synced.RestartRequired {
		sc.Warn("同步的设置要重启节点进程才生效")
	}
	f.resumePolling(run.node)
	return nil
}

// resumePolling 让节点的轮询协程开始或恢复：在等重新确认指纹或重新授权时叫它重新连接，还没有时启动
func (f *clusterFleet) resumePolling(node *fleetNode) {
	node.live.mu.Lock()
	blocked := node.live.hostKeyChanged || node.live.keyRefused
	node.live.mu.Unlock()
	f.mu.Lock()
	running := node.poller != nil
	f.mu.Unlock()
	if running {
		if blocked {
			node.signalReauthorized()
		}
		node.wake()
		return
	}
	f.startPolling(node)
}

// stepProxyCheck 为第 15 步（D35）：主控有 IP 池时让节点抽测它（POST /api/proxy/test {"pool":…,"samples":3}），否则有 PROXY 时测它，都
// 没有时跳过。每个出口都要有浏览器与直连两条路径的 IP，否则失败（proxy_check，原因打码）
func (run *provisionRun) stepProxyCheck(ctx context.Context, sc *fleet.StepContext) error {
	cfg, err := run.controllerConfig()
	if err != nil {
		return err
	}
	var input api.ProxyTestInput
	switch {
	case cfg.ProxyPool.Enabled():
		input = api.ProxyTestInput{Pool: proxyPoolToAPI(cfg.ProxyPool), Samples: 3}
	case strings.TrimSpace(cfg.Proxy) != "":
		input = api.ProxyTestInput{Proxy: cfg.Proxy}
	default:
		return fleet.SkipStep("主控没有设置代理与 IP 池")
	}
	secrets, err := run.nodeSecrets()
	if err != nil {
		return err
	}
	if secrets.AdminToken() == "" {
		return &fleet.StepError{Category: fleet.CategoryInternal, Text: "还没有节点的管理令牌"}
	}
	record, err := run.record()
	if err != nil {
		return err
	}
	conn, err := run.nodeConn(ctx)
	if err != nil {
		return err
	}
	body, err := json.Marshal(input)
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryInternal, Text: "编码代理检查的请求失败"}
	}
	defer cluster.ZeroBytes(body)
	checkCtx, cancel := context.WithTimeout(ctx, clusterProxyCheckTimeout)
	defer cancel()
	target := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(record.NodePort)) + "/api/proxy/test"
	request, err := http.NewRequestWithContext(checkCtx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryInternal, Text: "代理检查的请求不对"}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Admin-Token", secrets.AdminToken())
	response, err := conn.Transport().RoundTrip(request)
	if err != nil {
		return &fleet.StepError{Category: fleet.CategoryProxyCheck, Text: "代理检查失败：连接节点出错"}
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, clusterNodeBodyLimit+1))
	switch {
	case err != nil:
		return &fleet.StepError{Category: fleet.CategoryProxyCheck, Text: "代理检查失败：读回答出错"}
	case len(data) > clusterNodeBodyLimit:
		return &fleet.StepError{Category: fleet.CategoryProxyCheck, Text: "代理检查的回答过长"}
	case response.StatusCode != http.StatusOK:
		return &fleet.StepError{Category: fleet.CategoryProxyCheck, Text: fmt.Sprintf("代理检查失败：节点回答 HTTP %d%s",
			response.StatusCode, nodeErrorMessage(data))}
	}
	var result api.ProxyTestResult
	if err := json.Unmarshal(data, &result); err != nil {
		return &fleet.StepError{Category: fleet.CategoryProxyCheck, Text: "代理检查的回答格式不对"}
	}
	samples := result.Samples
	if input.Pool == nil {
		samples = []api.ProxyTestSample{{Slot: "PROXY", Browser: result.Browser, Direct: result.Direct}}
	}
	if len(samples) == 0 {
		return &fleet.StepError{Category: fleet.CategoryProxyCheck, Text: "代理检查没有结果"}
	}
	var failures []string
	for _, sample := range samples {
		if sample.Browser.IP != "" && sample.Direct.IP != "" {
			fmt.Fprintf(sc.Output, "出口 %s：浏览器 %s，直连 %s\n", cluster.CutChars(sample.Slot, 40), cluster.CutChars(sample.Browser.IP, 64),
				cluster.CutChars(sample.Direct.IP, 64))
			continue
		}
		reason := sample.Browser.Error
		if reason == "" {
			reason = sample.Direct.Error
		}
		if reason == "" {
			reason = "没有拿到出口 IP"
		}
		failures = append(failures, "出口 "+cluster.CutChars(sample.Slot, 40)+"："+cluster.CutChars(reason, 200))
	}
	if len(failures) > 0 {
		return &fleet.StepError{Category: fleet.CategoryProxyCheck, Text: "节点经代理访问不通（多半是代理服务商没有把节点的出口 IP 加进白名单）：" +
			strings.Join(failures, "；")}
	}
	return nil
}

// nodeErrorMessage 返回节点 {"error":{"message"}} 里的说明（前面带“：”；没有时为空）
func nodeErrorMessage(data []byte) string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil || strings.TrimSpace(body.Error.Message) == "" {
		return ""
	}
	return "：" + cluster.CutChars(body.Error.Message, 300)
}

// stepEnvParity 为第 16 步：比对节点与主控的环境（字体包、fc-list 的摘要、Camoufox 文件的摘要、Mesa/GL 包）；不同的记为警告，从不
// 让这一步失败（两边读不出来时也只警告）
func (run *provisionRun) stepEnvParity(ctx context.Context, sc *fleet.StepContext) error {
	local, err := run.localParity(ctx)
	if err != nil {
		sc.Warn("读不出主控本机的环境，没有比对：" + err.Error())
		return nil
	}
	out, err := run.capture(ctx, fleet.VerbCheckDeps)
	if err != nil {
		sc.Warn("读不出节点的环境，没有比对：" + err.Error())
		return nil
	}
	node, err := fleet.ParseCheckDeps(out)
	if err != nil {
		sc.Warn("节点的环境读不懂，没有比对")
		return nil
	}
	warnings := parityWarnings(local, node)
	for _, warning := range warnings {
		sc.Warn(warning)
	}
	if len(warnings) == 0 {
		fmt.Fprintln(sc.Output, "节点的字体、Camoufox 与 Mesa/GL 与主控一致")
	}
	return nil
}

// parityWarnings 返回节点与主控环境不同的地方（摘要只写前 12 位）
func parityWarnings(local, node fleet.CheckDeps) []string {
	var warnings []string
	if missing, extra := listDiff(local.FontPackages, node.FontPackages); len(missing)+len(extra) > 0 {
		warnings = append(warnings, "字体包与主控不同："+diffText(missing, extra))
	}
	if local.FontsHash != node.FontsHash {
		warnings = append(warnings, "fc-list 的字体清单与主控不同（主控 "+parityDigest(local.FontsHash)+"，节点 "+parityDigest(node.FontsHash)+"）")
	}
	for _, name := range []string{"camoufox-bin", "libxul.so"} {
		if local.Camoufox[name] != node.Camoufox[name] {
			warnings = append(warnings, "Camoufox 的 "+name+" 与主控不同（主控 "+parityDigest(local.Camoufox[name])+"，节点 "+
				parityDigest(node.Camoufox[name])+"）")
		}
	}
	if missing, extra := listDiff(local.GLPackages, node.GLPackages); len(missing)+len(extra) > 0 {
		warnings = append(warnings, "Mesa/GL 包与主控不同："+diffText(missing, extra))
	}
	return warnings
}

// parityDigest 返回环境比对里摘要的写法：前 12 位，没有时为“无”
func parityDigest(sum string) string {
	if sum == "" {
		return "无"
	}
	return shortSHA(sum)
}

// listDiff 返回主控有、节点没有的（missing）与节点有、主控没有的（extra）
func listDiff(local, node []string) (missing, extra []string) {
	for _, item := range local {
		if !slices.Contains(node, item) {
			missing = append(missing, item)
		}
	}
	for _, item := range node {
		if !slices.Contains(local, item) {
			extra = append(extra, item)
		}
	}
	return missing, extra
}

// diffText 写出两边不同的条目（各至多 10 个）
func diffText(missing, extra []string) string {
	limit := func(items []string) string {
		if len(items) > 10 {
			return strings.Join(items[:10], "、") + " 等 " + strconv.Itoa(len(items)) + " 个"
		}
		return strings.Join(items, "、")
	}
	var parts []string
	if len(missing) > 0 {
		parts = append(parts, "节点缺 "+limit(missing))
	}
	if len(extra) > 0 {
		parts = append(parts, "节点多 "+limit(extra))
	}
	return strings.Join(parts, "；")
}

// removeIfExists 删掉一个文件（不存在时不算错）
func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
