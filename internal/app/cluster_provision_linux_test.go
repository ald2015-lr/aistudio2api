package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 主控按步骤装机（cluster_provision.go）与添加、探测、重试接口（cluster_nodes_api.go）的整条链路（规格测试 6–17）。节点是 127.0.0.1
// 上测试自己起的进程内 SSH 服务器（sshtest）：
//   - 密码用户（root 或能用 sudo 的用户）的会话交给 sshtest 的默认外壳：预检与 root 装机脚本在真的 bash 里跑，测试进程是 root 时
//     一律经 setpriv 降为 65534（从不以 root 跑脚本，§0.4）；渲染时的 testHooks 让脚本只碰临时目录里的假根，会改系统状态的命令与
//     要受控回答的命令都换成桩（provisionStub）；
//   - aistudio 用户的公钥会话一律交给真的分发器（ctlscript/cluster-ctl.sh 的副本，同目录一份临时的 cluster-ctl.conf：安装目录在临时
//     目录里，NODE_USER 为当前用户，TEST_PATH_PREFIX 指向 check-deps 用的桩）；aistudio 认的公钥在 verify-key 之前按假根里 root 装机
//     脚本写好的 authorized_keys 换上（与真实的 sshd 一样只认装上的那一行）；
//   - 转发只放行 127.0.0.1 上的假节点 HTTP 服务（/health、/internal/cluster/v1/status、node-settings、/api/config、/api/proxy/test；
//     状态查询与 node-settings 按分发器写好的 node.json 核对节点令牌，状态查询另核对主控 ID；/api/config 没有 PUT 过时按分发器写好的
//     节点 .env 现算，见 serveConfig）；
//   - 程序包的程序是 /bin/sleep 的副本、不压缩；包里的 start.sh 为桩：start 时以后台的 ./aistudio2api 300（就是 sleep）当节点
//     程序、写 pid 文件与 .admin-token，测试结束时杀掉（provisionEnv.killNode）。
//
// 只连 127.0.0.1，不联网；计时只用有期限的轮询（跨真实的 SSH 连接与子进程），不断言墙钟时长

// provisionStub 为预检与 root 装机脚本共用的桩命令（按自己的文件名区分）：每次调用都记下参数（参数个数加各参数，NUL 分隔）。
// 回答取自控制目录（@CONTROL@）：glibc 版本、sshd -T、ss、apt-cache、locale、fc-list、dpkg-query；apt-get 在有 apt-get.exit 时失败，
// sshd -t 在有 sshd-t.exit 时失败；useradd 记下节点用户（之后 getent、id 按它回答），install -d -o 记下目录的属主（之后 stat 的 %U
// 按它回答，其余为 root）；runuser 以当前用户执行命令；chown、usermod、systemctl、locale-gen、ufw、crontab 只记录
const provisionStub = `#!/bin/bash
set -u
name="${0##*/}"
rec='@RECORDS@'
ctl='@CONTROL@'
{ printf '%d\0' "$(($# + 1))"; printf '%s\0' "$name" "$@"; } >>"$rec/calls"
case "$name" in
timedatectl) echo yes ;;
ldd)
	v="$(cat "$ctl/glibc")"
	printf 'ldd (Ubuntu GLIBC %s-0ubuntu3.8) %s\n' "$v" "$v"
	;;
df)
	printf '%s\n' 'Filesystem     1024-blocks     Used Available Capacity Mounted on' \
		'/dev/vda1         103081248 20000000  41943040 21% /'
	;;
locale)
	cat "$ctl/locale.out"
	if [[ -f "$rec/locale-generated" ]]; then cat "$rec/locale-generated"; fi
	;;
fc-list | dpkg-query | ss | apt-cache) exec cat "$ctl/$name.out" ;;
sshd)
	case "${1-}" in
	-t) if [[ -f "$ctl/sshd-t.exit" ]]; then exit "$(cat "$ctl/sshd-t.exit")"; fi ;;
	-T)
		printf '%s\n' "$*" >>"$rec/sshd-T.args"
		exec cat "$ctl/sshd-T.out"
		;;
	esac
	;;
apt-get)
	if [[ -f "$ctl/apt-get.exit" ]]; then echo 'E: 测试：apt-get 失败' >&2; exit "$(cat "$ctl/apt-get.exit")"; fi
	;;
systemctl) if [[ "${1-}" == is-active ]]; then echo active; fi ;;
useradd)
	home="" prev=""
	for arg in "$@"; do
		if [[ "$prev" == --home-dir ]]; then home="$arg"; fi
		prev="$arg"
	done
	printf '%s:x:998:998::%s:/bin/bash\n' "${*: -1}" "$home" >"$rec/passwd"
	;;
getent) if [[ -f "$rec/passwd" ]]; then exec cat "$rec/passwd"; fi; exit 2 ;;
id)
	case "${1-}" in
	-u) if [[ -f "$rec/passwd" ]]; then echo 998; else echo 'id: no such user' >&2; exit 1; fi ;;
	-nG) echo "${*: -1}" ;;
	esac
	;;
sudo) echo 'User aistudio is not allowed to run sudo on node1.' ;;
runuser)
	if [[ "${1-}" != -u || "${3-}" != -- ]]; then echo 'runuser 桩：参数不对' >&2; exit 2; fi
	shift 3
	exec "$@"
	;;
stat)
	format="${2-}" path="${*: -1}" owner=root token='%U'
	if [[ -f "$rec/stat-owner" ]]; then
		while IFS=$'\t' read -r entry value; do if [[ "$entry" == "$path" ]]; then owner="$value"; fi; done <"$rec/stat-owner"
	fi
	PATH=/usr/bin:/bin
	exec stat -c "${format//"$token"/$owner}" -- "$path"
	;;
install)
	directory=0 mode="" owner="" args=()
	while (($#)); do
		case "$1" in
		-d) directory=1 ;;
		-o) owner="$2"; shift ;;
		-g) shift ;;
		-m) mode="$2"; shift ;;
		*) args+=("$1") ;;
		esac
		shift
	done
	if ((directory)); then
		for target in "${args[@]}"; do
			mkdir -p -- "$target"
			[[ -z "$mode" ]] || chmod "$mode" -- "$target"
			[[ -z "$owner" ]] || printf '%s\t%s\n' "$target" "$owner" >>"$rec/stat-owner"
		done
	else
		cp -- "${args[0]}" "${args[1]}"
		[[ -z "$mode" ]] || chmod "$mode" -- "${args[1]}"
	fi
	;;
locale-gen) printf '%s\n' "${1-}" | sed 's/UTF-8/utf8/' >>"$rec/locale-generated" ;;
ufw) if [[ "${1-}" == status ]]; then echo 'Status: inactive'; fi ;;
esac
exit 0
`

// provisionStubNames 为装了桩的命令
var provisionStubNames = []string{"timedatectl", "ldd", "df", "locale", "fc-list", "dpkg-query", "ss", "apt-cache", "sshd", "apt-get",
	"systemctl", "useradd", "getent", "id", "sudo", "runuser", "stat", "install", "locale-gen", "ufw", "chown", "usermod", "crontab"}

// provisionSSHD 为 sshd -T 桩的默认回答（允许转发与公钥登录，密钥在 .ssh/authorized_keys）
const provisionSSHD = "port 22\nallowtcpforwarding yes\ndisableforwarding no\npermitopen any\n" +
	"authorizedkeysfile .ssh/authorized_keys .ssh/authorized_keys2\npubkeyauthentication yes\nstrictmodes yes\npermitrootlogin yes\n"

// provisionStartStub 为程序包里的 start.sh 桩（装到节点的安装目录里，分发器以 cron 那样的环境在自己的会话里跑它）：记下命令；start
// 与 restart 以后台的 ./aistudio2api 300 当节点程序（/bin/sleep 的副本），写 pid 文件与 .admin-token（取自控制目录）并输出带令牌的
// 登录地址；控制目录里有 start-fail-once 时这一次失败；stop 结束节点程序
const provisionStartStub = `#!/bin/bash
ctl='@CONTROL@'
verb="${1-}"
printf '%s\n' "$verb" >>"$ctl/start.calls"
case "$verb" in
start | restart)
	if [[ -f "$ctl/start-fail-once" ]]; then rm -f "$ctl/start-fail-once"; echo '启动失败（测试的桩）'; exit 1; fi
	mkdir -p run
	if [[ -f run/aistudio2api.pid ]]; then kill "$(cat run/aistudio2api.pid)" 2>/dev/null || true; fi
	nohup ./aistudio2api 300 >/dev/null 2>&1 </dev/null &
	echo "$!" >run/aistudio2api.pid
	cp "$ctl/admin-token" .admin-token
	chmod 600 .admin-token
	echo "管理页面：http://127.0.0.1:2048/?admin_token=$(cat .admin-token)"
	;;
stop)
	if [[ -f run/aistudio2api.pid ]]; then kill "$(cat run/aistudio2api.pid)" 2>/dev/null || true; fi
	rm -f run/aistudio2api.pid
	;;
esac
exit 0
`

// provisionCheckDepsStubs 为分发器 check-deps 用的桩（TEST_PATH_PREFIX）
var provisionCheckDepsStubs = map[string]string{
	"ldd":        "#!/bin/bash\nexit 0\n",
	"dpkg-query": "#!/bin/bash\nprintf '%s\\n' 'ii  fonts-dejavu-core=2.37-2build1' 'ii  libgbm1=23.2.1-1ubuntu3.1~22.04.3'\n",
	"fc-list":    "#!/bin/bash\nprintf '%s\\n' '/usr/share/fonts/a.ttf: A:style=Regular'\n",
	"locale":     "#!/bin/bash\nprintf '%s\\n' C C.utf8 POSIX\n",
}

// provisionEnvOptions 为装机测试环境的设置
type provisionEnvOptions struct {
	// sudo 为空时登录用户为 root；否则登录用户为 ops，sshtest 的假 sudo 按这个模式；sudoPassword 不为空时 sudo 认的密码与登录密码不同
	sudo, sudoPassword string
	// password 为登录密码（空为运行时生成的）
	password string
	// echoStdin 为 sshtest 把会话的 stdin 原样写进 stderr；originalAddr 为会话里 SSH_CONNECTION 的第一段
	echoStdin    bool
	originalAddr string
	// camoufox 为主控 .env 的 WAA 后端改成 camoufox（主控已经按 go 装配好，只影响节点的 .env：check-deps 不跳过）
	camoufox bool
	// keepLocalCheck 为不放行回环地址（D62 的检查照常）
	keepLocalCheck bool
	// fleet 另外设节点管理只给测试的字段
	fleet func(f *clusterFleet)
}

// provisionEnv 为一套装机测试环境
type provisionEnv struct {
	*controllerTestEnv
	t *testing.T
	f *clusterFleet
	// base 为临时目录（os.MkdirTemp，已解析符号链接）；shell 为 sshtest 外壳的工作目录（假根、桩与控制文件都在里面，降权时整个交给
	// 65534）
	base, shell, fakeRoot, stubs, control, records string
	// ctlScript 为分发器的副本（同目录有 cluster-ctl.conf）；install 为分发器的安装目录；ctlControl 为 start.sh 桩的控制目录
	ctlScript, ctlStubs, install, ctlControl string
	bundleDir                                string
	server                                   *sshtest.Server
	nodeHTTP                                 *httptest.Server
	nodePort                                 int
	loginUser, password                      string
	adminToken                               string

	// hostKeyDir 为主控本机 sshd 主机公钥的目录（clusterFleet.hostKeyDir：默认是空的，测试 NAT 连回主控时放进 sshtest 的主机公钥）
	hostKeyDir string

	mu sync.Mutex
	// verbs 为分发器收到的命令（按顺序）；events 为发出的 cluster 事件；bodies 为接口回答的正文；nodeRequests 为假节点服务收到的路径
	verbs        []string
	events       []api.AdminEvent
	bodies       []string
	nodeRequests []string
	// installedKey 为 verify-key 之前换上的公钥行（authorized_keys 里主控的那一行）
	installedKey string
	// finishes 为装机事件里第一次看到结束的操作时操作锁放开了没有（recordEvent 记、waitDone 断言）
	finishes map[*clusterNodeOp]bool
	// hook 为测试另外的每一步之前的回调
	hook atomic.Pointer[func(ctx context.Context, run *provisionRun, step string)]
	// boot 为假节点状态里节点进程的启动时刻（开始时为一小时前；分发器的 restart 成功之后改为那一刻：主控按启动时刻前移判断重启了，D61）；
	// holdBoot 为真时 restart 成功也不改（节点进程没有真的重启）
	boot     atomic.Pointer[time.Time]
	holdBoot atomic.Bool
	// finished 为分发器跑完的命令（按顺序，整条命令行）
	finished []string
	// gates 为分发器命令开始之前要等的通道（命令的第一个词 → 通道；blockVerb 设置）
	gates sync.Map
	// adminTokenOutput 不为 nil 时 read-admin-token 不跑分发器、直接输出它（测试主控对管理令牌的校验，D53）
	adminTokenOutput atomic.Pointer[string]
	// failures 为下一次要失败的分发器命令（命令的第一个词 → 写进 stderr 的一行；failVerb 设置，用一次）
	failures sync.Map
	// acceptedAdmin 不为 nil 时假节点服务只认这个管理令牌（换了节点的管理令牌；nil 为 adminToken）
	acceptedAdmin atomic.Pointer[string]
	// nodeConfig 为假节点服务的 /api/config（nil 时 GET 按分发器写好的节点 .env 现算，像真的节点一样；PUT 记下正文，之后 GET 回答它）；
	// configPuts 为收到的 PUT 正文；nice 为 node-settings 记下的 nice 加 1（0 为还没收到，状态里回显），niceSends 为收到的 node-settings
	nodeConfig []byte
	configPuts [][]byte
	nice       atomic.Int64
	niceSends  []int
	// intercept 不为 nil 时假节点服务的每个请求先交给它，返回真时已经处理完（查看节点的测试让节点不回答）
	intercept atomic.Pointer[func(w http.ResponseWriter, r *http.Request) bool]
}

// provisionPathPattern 为脚本路径允许的字符（与 fleet 的规则相同：临时目录的路径要能渲染进脚本）
var provisionPathPattern = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)

// newProvisionEnv 建一套装机测试环境（见本文件开头）
func newProvisionEnv(t *testing.T, options provisionEnvOptions) *provisionEnv {
	t.Helper()
	sshtest.RequireBash(t, true)
	for _, tool := range []string{"python3", "curl", "setsid", "sha256sum", "ps", "pgrep"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("没有 %s（分发器要用），跳过", tool)
		}
	}
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`).MatchString(me.Username) {
		t.Skip("当前用户名不合分发器 NODE_USER 的规则，跳过")
	}
	base, err := os.MkdirTemp("", "aistudio2api-provision-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if base, err = filepath.EvalSymlinks(base); err != nil {
		t.Fatal(err)
	}
	if !provisionPathPattern.MatchString(base) {
		t.Skip("临时目录的路径含脚本路径不允许的字符，跳过")
	}
	env := &provisionEnv{t: t, base: base, shell: filepath.Join(base, "shell"), password: options.password, loginUser: "root"}
	env.fakeRoot = filepath.Join(env.shell, "root")
	env.stubs = filepath.Join(env.shell, "stubs")
	env.control = filepath.Join(env.shell, "control")
	env.records = filepath.Join(env.shell, "records")
	env.ctlScript = filepath.Join(base, "ctl", "lib", "cluster-ctl")
	env.ctlStubs = filepath.Join(base, "ctl", "stubs")
	env.install = filepath.Join(base, "ctl", "install")
	env.ctlControl = filepath.Join(base, "ctl", "control")
	env.bundleDir = filepath.Join(base, "bundle")
	env.hostKeyDir = filepath.Join(base, "controller-ssh")
	for _, dir := range []string{env.fakeRoot, env.stubs, env.control, env.records, filepath.Join(env.fakeRoot, "opt"),
		filepath.Join(env.fakeRoot, "etc", "ssh", "sshd_config.d"), filepath.Dir(env.ctlScript), env.ctlStubs, env.install,
		env.ctlControl, env.bundleDir, env.hostKeyDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if env.password == "" {
		env.password = "pw-" + randomHexForTest(t, 12)
	}
	env.adminToken = randomHexForTest(t, 32)
	env.writeNodeFiles()
	t.Cleanup(env.killNode)
	env.startNodeHTTP()
	env.startSSH(options)

	required, static, err := fleet.RequiredGLIBC(filepath.Join(env.bundleDir, "aistudio2api-src"))
	if err != nil {
		t.Fatal(err)
	}
	if static || required == "" {
		required = "2.35"
	}
	writeProvisionFile(t, filepath.Join(env.control, "glibc"), required, 0o644)

	env.controllerTestEnv = newControllerTestEnv(t, controllerTestOptions{fleet: func(f *clusterFleet) {
		env.f = f
		f.allowLocalTargets = !options.keepLocalCheck
		f.hostKeyDir = env.hostKeyDir
		f.testHooks = fleet.TestHooks{Root: env.fakeRoot, PathPrefix: env.stubs}
		f.bundleSource = &fleet.BundleSource{Dir: env.bundleDir, Binary: filepath.Join(env.bundleDir, "aistudio2api-src")}
		f.bundleOptions = &fleet.BundleOptions{GzipLevel: gzip.NoCompression}
		f.nodePort = env.nodePort
		f.pollInterval = 50 * time.Millisecond
		f.parityLocal = func(context.Context) ([]byte, error) {
			return []byte(`{"ctl_version":1,"missing":[],"versions_missing":[],"camoufox":{},"fonts_hash":"",` +
				`"font_packages":["fonts-dejavu-core=2.37-2build1","fonts-noto-cjk=1:20220127+repack1-1"],"gl_packages":[],` +
				`"locales":["C","C.utf8","POSIX"]}` + "\n"), nil
		}
		f.provisionHook = env.beforeStep
		f.controller.publish = env.recordEvent
		if options.fleet != nil {
			options.fleet(f)
		}
	}})
	env.writeCtlConf(me.Username)
	if options.camoufox {
		cfg, err := config.Load(".env")
		if err != nil {
			t.Fatal(err)
		}
		cfg.WAABackend = config.WAABackendCamoufox
		if err := cfg.Save(".env"); err != nil {
			t.Fatal(err)
		}
	}
	return env
}

// writeProvisionFile 写一个文件（上级目录不存在时建好）
func writeProvisionFile(t *testing.T, path, content string, mode os.FileMode) {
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
}

// writeNodeFiles 写假根（22.04 的 os-release、meminfo、带 universe 的 sources.list）、桩命令与控制文件、分发器的副本与 check-deps
// 的桩、程序包的来源（/bin/sleep 的副本、start.sh 桩、.env.example）
func (env *provisionEnv) writeNodeFiles() {
	t := env.t
	writeProvisionFile(t, filepath.Join(env.fakeRoot, "etc", "os-release"), "NAME=\"Ubuntu\"\nVERSION_ID=\"22.04\"\nID=ubuntu\n", 0o644)
	writeProvisionFile(t, filepath.Join(env.fakeRoot, "proc", "meminfo"), "MemTotal:       33554432 kB\n", 0o644)
	writeProvisionFile(t, filepath.Join(env.fakeRoot, "etc", "apt", "sources.list"),
		"deb http://mirror.example.com/ubuntu jammy main restricted universe\n", 0o644)
	stub := strings.NewReplacer("@RECORDS@", env.records, "@CONTROL@", env.control).Replace(provisionStub)
	for _, name := range provisionStubNames {
		writeProvisionFile(t, filepath.Join(env.stubs, name), stub, 0o755)
	}
	env.controlFile("sshd-T.out", provisionSSHD)
	env.controlFile("ss.out", "LISTEN 0      4096         0.0.0.0:22        0.0.0.0:*\n")
	env.controlFile("apt-cache.out", "earlyoom:\n  Installed: (none)\n  Candidate: 1.6.2-1\n")
	env.controlFile("locale.out", "C\nC.utf8\nPOSIX\n")
	env.controlFile("fc-list.out", "/usr/share/fonts/a.ttf: A:style=Regular\n")
	env.controlFile("dpkg-query.out", "ii  fonts-dejavu-core=2.37-2build1\nii  libgbm1=23.2.1-1ubuntu3.1~22.04.3\n")

	writeProvisionFile(t, env.ctlScript, string(fleet.DispatcherScript), 0o755)
	for name, content := range provisionCheckDepsStubs {
		writeProvisionFile(t, filepath.Join(env.ctlStubs, name), content, 0o755)
	}
	writeProvisionFile(t, filepath.Join(env.ctlControl, "admin-token"), env.adminToken+"\n", 0o600)
	sleep, err := os.ReadFile("/bin/sleep")
	if err != nil {
		t.Skip("没有 /bin/sleep，跳过")
	}
	writeProvisionFile(t, filepath.Join(env.bundleDir, "aistudio2api-src"), string(sleep), 0o755)
	writeProvisionFile(t, filepath.Join(env.bundleDir, "start.sh"),
		strings.ReplaceAll(provisionStartStub, "@CONTROL@", env.ctlControl), 0o755)
	writeProvisionFile(t, filepath.Join(env.bundleDir, ".env.example"), "# 示例\n", 0o644)
}

// controlFile 写一个给桩命令的控制文件
func (env *provisionEnv) controlFile(name, content string) {
	env.t.Helper()
	writeProvisionFile(env.t, filepath.Join(env.control, name), content, 0o644)
}

// writeCtlConf 写分发器副本的 cluster-ctl.conf（主控 ID 在主控装配之后才知道）
func (env *provisionEnv) writeCtlConf(nodeUser string) {
	conf := fmt.Sprintf("CTL_VERSION=1\nINSTALL_DIR=%s\nNODE_PORT=%d\nCONTROLLER_ID=%s\nNODE_USER=%s\nAUTHORIZED_KEYS=%s\nTEST_PATH_PREFIX=%s\n",
		env.install, env.nodePort, env.controller.controllerID(), nodeUser, filepath.Join(env.install, ".ssh", "authorized_keys"),
		env.ctlStubs)
	writeProvisionFile(env.t, filepath.Join(filepath.Dir(env.ctlScript), "cluster-ctl.conf"), conf, 0o644)
}

// killNode 结束 start.sh 桩拉起的节点程序（pid 文件里的、程序在安装目录下的）
func (env *provisionEnv) killNode() {
	data, err := os.ReadFile(filepath.Join(env.install, "run", "aistudio2api.pid"))
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return
	}
	if exe, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe"); err == nil && strings.HasPrefix(exe, env.install+"/") {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// nodeIdentity 读分发器写好的 node.json（还没写时 ok 为假）
func (env *provisionEnv) nodeIdentity() (cluster.NodeIdentity, bool) {
	var identity cluster.NodeIdentity
	data, err := os.ReadFile(filepath.Join(env.install, "runtime", "cluster", "node.json"))
	if err != nil || json.Unmarshal(data, &identity) != nil {
		return cluster.NodeIdentity{}, false
	}
	return identity, true
}

// startNodeHTTP 起假节点的 HTTP 服务（127.0.0.1 的随机端口，也是节点端口）
func (env *provisionEnv) startNodeHTTP() {
	booted := time.Now().Add(-time.Hour)
	env.boot.Store(&booted)
	env.nodeHTTP = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		env.nodeRequests = append(env.nodeRequests, r.Method+" "+r.URL.Path)
		env.mu.Unlock()
		if intercept := env.intercept.Load(); intercept != nil && (*intercept)(w, r) {
			return
		}
		switch {
		case r.URL.Path == "/health":
			_, _ = w.Write([]byte("ok"))
		case r.Method == http.MethodPost && r.URL.Path == clusterStatusPath:
			identity, ok := env.nodeIdentity()
			if !ok {
				http.Error(w, "not ready", http.StatusServiceUnavailable)
				return
			}
			if r.Header.Get(api.ClusterTokenHeader) != identity.NodeToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			var request cluster.StatusRequest
			_ = json.NewDecoder(r.Body).Decode(&request)
			if request.ControllerID != identity.ControllerID {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"controller_mismatch","message":"集群：主控 ID 不符"}}`))
				return
			}
			loopback := true
			status := cluster.NodeStatus{
				NodeID: identity.NodeID, ClusterProto: cluster.ProtoVersion(), State: cluster.NodeStateInert,
				InertReason: cluster.InertUnclaimed, Service: "stopped", Time: time.Now(), BootMS: time.Since(*env.boot.Load()).Milliseconds(),
				Host: &cluster.HostStats{CPUs: 8, MemTotalMB: 32 << 10}, ListenLoopback: &loopback, Accounts: &cluster.AccountCounts{},
			}
			if stored := env.nice.Load(); stored > 0 {
				nice := int(stored - 1)
				status.BrowserNice = &nice
			}
			_ = json.NewEncoder(w).Encode(status)
		case r.Method == http.MethodPost && r.URL.Path == clusterNodeSettingsPath:
			env.nodeSettings(w, r)
		case r.Header.Get("X-Admin-Token") != env.acceptedAdminToken():
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case r.URL.Path == "/api/config":
			env.serveConfig(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/api/proxy/test":
			var input api.ProxyTestInput
			_ = json.NewDecoder(r.Body).Decode(&input)
			result := api.ProxyTestResult{Proxy: "http://127.0.0.1"}
			for slot := 0; slot < max(input.Samples, 1); slot++ {
				result.Samples = append(result.Samples, api.ProxyTestSample{Slot: strconv.Itoa(20001 + slot),
					Browser: api.ProxyTestProbe{IP: "127.0.0." + strconv.Itoa(slot+2)}, Direct: api.ProxyTestProbe{IP: "127.0.0." + strconv.Itoa(slot+2)}})
			}
			_ = json.NewEncoder(w).Encode(result)
		default:
			http.NotFound(w, r)
		}
	}))
	env.t.Cleanup(env.nodeHTTP.Close)
	_, port, err := net.SplitHostPort(env.nodeHTTP.Listener.Addr().String())
	if err != nil {
		env.t.Fatal(err)
	}
	env.nodePort, _ = strconv.Atoi(port)
}

// acceptedAdminToken 返回假节点服务此刻认的管理令牌
func (env *provisionEnv) acceptedAdminToken() string {
	if accepted := env.acceptedAdmin.Load(); accepted != nil {
		return *accepted
	}
	return env.adminToken
}

// nodeSettings 为假节点的 node-settings（D10）：节点令牌对、取值合规时记下 nice（之后的状态回显它），回答 200
func (env *provisionEnv) nodeSettings(w http.ResponseWriter, r *http.Request) {
	identity, ok := env.nodeIdentity()
	var settings cluster.NodeSettings
	if !ok || r.Header.Get(api.ClusterTokenHeader) != identity.NodeToken || json.NewDecoder(r.Body).Decode(&settings) != nil ||
		settings.Validate() != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	env.nice.Store(int64(*settings.BrowserNice) + 1)
	env.mu.Lock()
	env.niceSends = append(env.niceSends, *settings.BrowserNice)
	env.mu.Unlock()
	_, _ = w.Write([]byte(`{"applied":true}`))
}

// serveConfig 为假节点的 /api/config（管理令牌已核对）：GET 回答记下的设置，还没有 PUT 过时与真的节点一样按节点的 .env（分发器
// write-env 写的）现算；PUT 记下正文并原样回答（两个要重启的标志都为假）
func (env *provisionEnv) serveConfig(w http.ResponseWriter, r *http.Request) {
	env.mu.Lock()
	defer env.mu.Unlock()
	if r.Method == http.MethodPut {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		env.nodeConfig = data
		env.configPuts = append(env.configPuts, data)
	}
	if env.nodeConfig == nil {
		cfg, err := config.Load(filepath.Join(env.install, ".env"))
		if err != nil {
			http.Error(w, "config", http.StatusInternalServerError)
			return
		}
		data, err := json.Marshal(runtimeConfigDTO(cfg))
		if err != nil {
			http.Error(w, "config", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(data)
		return
	}
	_, _ = w.Write(env.nodeConfig)
}

// startSSH 起 sshtest：密码用户（root 或 ops）与 aistudio（公钥会话交给分发器的副本）
func (env *provisionEnv) startSSH(options provisionEnvOptions) {
	users := map[string]sshtest.User{fleet.DefaultNodeUser: {}}
	if options.sudo == "" {
		users["root"] = sshtest.User{Password: env.password}
	} else {
		env.loginUser = "ops"
		users["ops"] = sshtest.User{Password: env.password, Sudo: options.sudo, SudoPassword: options.sudoPassword}
	}
	env.server = sshtest.Start(env.t, sshtest.Options{
		Users: users, Forced: env.dispatch, ForwardTarget: env.nodeHTTP.Listener.Addr().String(), ShellDir: env.shell,
		EchoStdinToStderr: options.echoStdin, OriginalAddr: options.originalAddr,
	})
}

// dispatch 为 aistudio 的强制命令：记下命令，blockVerb 拦着这个命令时先等放行，再跑分发器的副本（runDispatcher）；failVerb 设了这个
// 命令时不跑分发器、把那一行写进 stderr 并以 1 退出；adminTokenOutput 设了时 read-admin-token 直接输出它；restart 成功之后假节点状态里的
// 启动时刻改为此刻（节点进程重启了）
func (env *provisionEnv) dispatch(session *sshtest.Session, original string) int {
	env.mu.Lock()
	env.verbs = append(env.verbs, original)
	env.mu.Unlock()
	verb, _, _ := strings.Cut(original, " ")
	if gate, ok := env.gates.Load(verb); ok {
		<-gate.(chan struct{})
	}
	if line, ok := env.failures.LoadAndDelete(verb); ok {
		fmt.Fprintln(session.Stderr, line.(string))
		return 1
	}
	if output := env.adminTokenOutput.Load(); output != nil && verb == string(fleet.VerbReadAdminToken) {
		fmt.Fprintln(session.Stdout, *output)
		return 0
	}
	code := env.runDispatcher(session, original)
	if code == 0 && verb == string(fleet.VerbRestart) && !env.holdBoot.Load() {
		booted := time.Now()
		env.boot.Store(&booted)
	}
	env.mu.Lock()
	env.finished = append(env.finished, original)
	env.mu.Unlock()
	return code
}

// blockVerb 让分发器命令 verb 开始之前等着，返回放行的函数（可以重复调用；测试结束时一定放行）
func (env *provisionEnv) blockVerb(verb fleet.Verb) func() {
	gate := make(chan struct{})
	env.gates.Store(string(verb), gate)
	var once sync.Once
	release := func() {
		once.Do(func() {
			env.gates.Delete(string(verb))
			close(gate)
		})
	}
	env.t.Cleanup(release)
	return release
}

// failVerb 让分发器命令 verb 下一次失败：不执行，stderr 写 line，退出码 1
func (env *provisionEnv) failVerb(verb fleet.Verb, line string) {
	env.failures.Store(string(verb), line)
}

// runDispatcher 以 SSH_ORIGINAL_COMMAND 跑分发器的副本（当前用户；stdin、stdout、stderr 接会话），返回退出码
func (env *provisionEnv) runDispatcher(session *sshtest.Session, original string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return runDispatcherCopy(ctx, session, env.ctlScript, env.install, original, "PATH=/usr/bin:/bin")
}

// runDispatcherCopy 在 dir 里跑分发器的副本 script：环境只有 SSH_ORIGINAL_COMMAND 与 environ，stdin、stdout、stderr 接会话，ctx 结束时
// 强制结束；返回退出码（跑不起来或被信号结束时为 70）
func runDispatcherCopy(ctx context.Context, session *sshtest.Session, script, dir, original string, environ ...string) int {
	command := exec.CommandContext(ctx, script)
	command.Env = append([]string{"SSH_ORIGINAL_COMMAND=" + original}, environ...)
	command.Dir = dir
	command.Stdin = session.Stdin
	command.Stdout = session.Stdout
	command.Stderr = session.Stderr
	err := command.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exitErr) && exitErr.ExitCode() >= 0:
		return exitErr.ExitCode()
	}
	fmt.Fprintf(session.Stderr, "测试：跑分发器失败：%v\n", err)
	return 70
}

// beforeStep 为装机每一步之前的回调：verify-key 之前按假根里 root 装机脚本写好的 authorized_keys 换上 aistudio 认的公钥（只认主控
// 的那一行），再调用测试另外的回调
func (env *provisionEnv) beforeStep(ctx context.Context, run *provisionRun, step string) {
	if step == fleet.StepVerifyKey {
		env.syncAuthorizedKey(run.id)
	}
	if hook := env.hook.Load(); hook != nil {
		(*hook)(ctx, run, step)
	}
}

// setHook 设测试另外的每一步之前的回调（nil 为去掉）
func (env *provisionEnv) setHook(hook func(ctx context.Context, run *provisionRun, step string)) {
	if hook == nil {
		env.hook.Store(nil)
		return
	}
	env.hook.Store(&hook)
}

// authorizedKeysPath 返回假根里节点用户的 authorized_keys
func (env *provisionEnv) authorizedKeysPath() string {
	return filepath.Join(env.fakeRoot, "opt", "aistudio2api", ".ssh", "authorized_keys")
}

// syncAuthorizedKey 按假根里的 authorized_keys 换上 aistudio 认的公钥（没有主控的那一行时不认任何公钥）
func (env *provisionEnv) syncAuthorizedKey(string) {
	data, _ := os.ReadFile(env.authorizedKeysPath())
	var key ssh.PublicKey
	line := ""
	for candidate := range strings.SplitSeq(string(data), "\n") {
		if strings.Contains(candidate, "aistudio2api-controller-") {
			if parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(candidate)); err == nil {
				key, line = parsed, candidate
			}
		}
	}
	env.mu.Lock()
	env.installedKey = line
	env.mu.Unlock()
	env.server.SetUser(fleet.DefaultNodeUser, sshtest.User{AuthorizedKey: key})
}

// recordEvent 记下一条管理事件。装机的事件里第一次看到这一次操作已经结束时，看操作锁放开了没有（记进 finishes）：页面收到“结束”马上
// 重试时不该撞上 409 cluster_node_busy；waitDone 等到这一条记下再返回并断言
func (env *provisionEnv) recordEvent(event api.AdminEvent) {
	env.mu.Lock()
	defer env.mu.Unlock()
	env.events = append(env.events, event)
	data, ok := event.Data.(clusterEventData)
	if !ok || data.Kind != "provision" || env.f == nil {
		return
	}
	node, ok := env.f.lookup(data.NodeID)
	if !ok {
		return
	}
	op := node.opState.Load()
	if op == nil || op.name != clusterOpProvision || op.state == clusterOpRunning {
		return
	}
	if _, seen := env.finishes[op]; seen {
		return
	}
	if env.finishes == nil {
		env.finishes = make(map[*clusterNodeOp]bool)
	}
	free := node.op.TryLock()
	if free {
		node.op.Unlock()
	}
	env.finishes[op] = free
}

// request 经处理器发一次带管理令牌的请求（默认来自 127.0.0.1、没有 Origin：按本机打开）；mutate 改请求
func (env *provisionEnv) request(method, target string, body any, mutate func(*http.Request)) *httptest.ResponseRecorder {
	env.t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			env.t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	request := httptest.NewRequest(method, target, reader)
	request.RemoteAddr = "127.0.0.1:40000"
	request.Header.Set("X-Admin-Token", clusterOffToken)
	request.Header.Set("Content-Type", "application/json")
	if mutate != nil {
		mutate(request)
	}
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	env.mu.Lock()
	env.bodies = append(env.bodies, recorder.Body.String())
	env.mu.Unlock()
	return recorder
}

// sshPort 返回 sshtest 的端口
func (env *provisionEnv) sshPort() int {
	_, port, _ := net.SplitHostPort(env.server.Addr)
	value, _ := strconv.Atoi(port)
	return value
}

// fingerprint 返回 sshtest 现在的主机密钥指纹（运行时算）
func (env *provisionEnv) fingerprint() string {
	return ssh.FingerprintSHA256(env.server.HostKeys()[0])
}

// probe 探测 sshtest 的主机密钥（期望 200）
func (env *provisionEnv) probe() api.ClusterProbeResult {
	env.t.Helper()
	return env.probeAt("127.0.0.1")
}

// probeAt 以 host 的写法探测 sshtest 的主机密钥（期望 200）
func (env *provisionEnv) probeAt(host string) api.ClusterProbeResult {
	env.t.Helper()
	recorder := env.request(http.MethodPost, "/api/cluster/nodes/probe", map[string]any{"host": host, "ssh_port": env.sshPort()}, nil)
	if recorder.Code != http.StatusOK {
		env.t.Fatalf("探测：%d %s", recorder.Code, recorder.Body.String())
	}
	var result api.ClusterProbeResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		env.t.Fatal(err)
	}
	return result
}

// addBody 返回添加的请求：probe 的结果、确认的与预期的指纹（运行时算）、登录用户与密码
func (env *provisionEnv) addBody(probe api.ClusterProbeResult) map[string]any {
	return map[string]any{"probe_id": probe.ProbeID, "fingerprint_confirmed": probe.Fingerprint,
		"expected_fingerprint": env.fingerprint(), "user": env.loginUser, "password": env.password}
}

// add 探测并添加（期望 202），返回节点 ID
func (env *provisionEnv) add(change func(body map[string]any)) string {
	env.t.Helper()
	body := env.addBody(env.probe())
	if change != nil {
		change(body)
	}
	recorder := env.request(http.MethodPost, "/api/cluster/nodes", body, nil)
	if recorder.Code != http.StatusAccepted {
		env.t.Fatalf("添加：%d %s", recorder.Code, recorder.Body.String())
	}
	var result api.ClusterAddNodeResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil || result.State != cluster.NodeRecordProvisioning ||
		cluster.ValidNodeID(result.NodeID) != nil {
		env.t.Fatalf("添加的回答不对：%s", recorder.Body.String())
	}
	return result.NodeID
}

// retry 发一次重试，返回回答
func (env *provisionEnv) retry(id string, body map[string]any) *httptest.ResponseRecorder {
	env.t.Helper()
	return env.request(http.MethodPost, "/api/cluster/nodes/"+id+"/provision/retry", body, nil)
}

// waitDone 等这一次装机结束（操作记为结束、发出了结束的 cluster 事件），断言这时操作锁已经放开（之后马上重试不会 409
// cluster_node_busy），返回节点记录与装机进度；期限 2 分钟
func (env *provisionEnv) waitDone(id string) (cluster.NodeRecord, fleet.Progress) {
	env.t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		if node, ok := env.f.lookup(id); ok {
			if op := node.opState.Load(); op != nil && op.name == clusterOpProvision && op.state != clusterOpRunning {
				env.mu.Lock()
				free, seen := env.finishes[op]
				env.mu.Unlock()
				if !seen {
					time.Sleep(20 * time.Millisecond)
					continue
				}
				if !free {
					env.t.Fatal("装机记为结束、发出 cluster 事件时操作锁还没放开（这时重试会 409 cluster_node_busy）")
				}
				record, _ := env.controller.nodeRecord(id)
				progress, _, err := fleet.ReadProgress(env.f.provisionPath(id))
				if err != nil {
					env.t.Fatal(err)
				}
				return record, progress
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	env.t.Fatalf("节点 %s 的装机一直没有结束", id)
	return cluster.NodeRecord{}, fleet.Progress{}
}

// waitReady 等装机结束并断言就绪
func (env *provisionEnv) waitReady(id string) (cluster.NodeRecord, fleet.Progress) {
	env.t.Helper()
	record, progress := env.waitDone(id)
	if record.State != cluster.NodeRecordReady {
		_, failed, _ := progress.FirstFailed()
		env.t.Fatalf("装机没有完成：记录 %s，失败的步骤 %s（%s）%s；输出 %q", record.State, failed.Name, failed.Category, failed.Error,
			failed.Output)
	}
	return record, progress
}

// waitFailed 等装机结束并断言在 step 失败（类别 category），返回失败的那一步
func (env *provisionEnv) waitFailed(id, step, category string) fleet.Step {
	env.t.Helper()
	record, progress := env.waitDone(id)
	_, failed, ok := progress.FirstFailed()
	if record.State != cluster.NodeRecordProvisionFailed || !ok || failed.Name != step || failed.Category != category {
		env.t.Fatalf("应在 %s 失败（%s）：记录 %s，失败的步骤 %s（%s）%s", step, category, record.State, failed.Name, failed.Category, failed.Error)
	}
	return failed
}

// resetOp 等下一次装机：清掉上一次结束的操作（waitDone 只认这一次之后的结束）
func (env *provisionEnv) resetOp(id string) {
	if node, ok := env.f.lookup(id); ok {
		node.opState.Store(nil)
	}
}

// commandsWith 返回 sshtest 收到的、含 part 的命令数
func (env *provisionEnv) commandsWith(part string) int {
	count := 0
	for _, command := range env.server.Commands() {
		if strings.Contains(command, part) {
			count++
		}
	}
	return count
}

// stubCalls 返回桩命令的调用（每条为命令名加参数）
func (env *provisionEnv) stubCalls() [][]string {
	data, _ := os.ReadFile(filepath.Join(env.records, "calls"))
	var calls [][]string
	fields := strings.Split(string(data), "\x00")
	for index := 0; index < len(fields)-1; {
		count, err := strconv.Atoi(fields[index])
		if err != nil || index+1+count > len(fields)-1 {
			env.t.Fatalf("桩的调用记录格式不对")
		}
		calls = append(calls, slices.Clone(fields[index+1:index+1+count]))
		index += 1 + count
	}
	return calls
}

// called 判断桩命令 name 被调用过
func (env *provisionEnv) called(name string) bool {
	return slices.ContainsFunc(env.stubCalls(), func(call []string) bool { return call[0] == name })
}

// verbList 返回分发器收到的命令（第一个词）
func (env *provisionEnv) verbList() []string {
	env.mu.Lock()
	defer env.mu.Unlock()
	verbs := make([]string, len(env.verbs))
	for index, command := range env.verbs {
		verbs[index], _, _ = strings.Cut(command, " ")
	}
	return verbs
}

// auditEntries 返回审计日志的各行
func (env *provisionEnv) auditEntries() []fleet.Entry {
	env.t.Helper()
	data, err := os.ReadFile(filepath.Join(env.dir, fleet.AuditFile))
	if err != nil {
		return nil
	}
	var entries []fleet.Entry
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var entry fleet.Entry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			env.t.Fatalf("审计日志的一行读不懂：%q", line)
		}
		entries = append(entries, entry)
	}
	return entries
}

// hasAudit 判断审计日志里有 action（节点为 node、结果为 result）的一行
func (env *provisionEnv) hasAudit(action, node, result string) bool {
	return slices.ContainsFunc(env.auditEntries(), func(entry fleet.Entry) bool {
		return entry.Action == action && entry.Node == node && entry.Result == result
	})
}

// logs 返回以 prefix 开头的运行日志
func (env *provisionEnv) logs(prefix string) []string {
	return logsWithPrefix(env.manager.requests, prefix)
}

// expectFileMode 断言 path 的类型与权限
func expectFileMode(t *testing.T, path string, dir bool, mode os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("%s：%v", filepath.Base(path), err)
	}
	if info.IsDir() != dir || info.Mode().Perm() != mode {
		t.Fatalf("%s 为 %v，期望 %v", filepath.Base(path), info.Mode(), mode)
	}
}

// collapseStatus 把连续的 status 合成一个（start 之后的查询次数不定）
func collapseStatus(verbs []string) []string {
	var out []string
	for _, verb := range verbs {
		if verb == string(fleet.VerbStatus) && len(out) > 0 && out[len(out)-1] == verb {
			continue
		}
		out = append(out, verb)
	}
	return out
}

// TestProvisionHappyPath 一次完整的装机（规格测试 6）：202；16 步都完成或带说明地跳过；记录就绪；秘密 0600、目录 0700；known_hosts
// 钉着主机密钥；分发器依次收到 status install-bundle write-env write-node-json write-launch-env enable start status… check-deps
// read-admin-token check-deps；节点的 .env 与 nodeConfigFor(...).RenderEnv() 逐字节相同（没有管理密码的值、没有容量键、只监听
// 127.0.0.1:<端口>）；verify-key 一完成密码就已清零（原来那份密码的缓冲，M31）；L33、L35 各一次；审计与 cluster 事件；记录的
// controller_ip 为 127.0.0.1、装上的密钥行带 from="127.0.0.1"；key_installed；之后轮询协程按就绪查询；探测不发凭据，root 会话从不要
// PTY、密码行从不交给 bash
func TestProvisionHappyPath(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{camoufox: true})
	// verify-key 之前复制一份 SecretBytes（与原值共用装着密码的那一格）：bundle 时它也要为空，即原来那份密码的缓冲真的清零了（换掉
	// run.secret 的指针不算）
	var secretAtBundle atomic.Int32
	var original atomic.Pointer[cluster.SecretBytes]
	// connect 一步（提交 7）之后、装机结束之前（记录还是装机中，轮询协程不下发 nice、不自动同步）：nice 与第一次同步都已经在 connect 里做完
	var connectDone atomic.Pointer[string]
	env.setHook(func(_ context.Context, run *provisionRun, step string) {
		switch step {
		case fleet.StepProxyCheck:
			env.mu.Lock()
			sends := slices.Clone(env.niceSends)
			env.mu.Unlock()
			last := run.node.syncNodeDTO()
			text := fmt.Sprintf("nice %v, 同步 %+v", sends, last)
			if slices.Equal(sends, []int{5}) && last != nil && last.Reason == clusterSyncReasonConnect && last.OK {
				text = "ok"
			}
			connectDone.Store(&text)
		case fleet.StepVerifyKey:
			if saved := *run.secret; !saved.Empty() {
				original.Store(&saved)
			}
		case fleet.StepBundle:
			if saved := original.Load(); saved != nil && saved.Empty() && run.secret.Empty() {
				secretAtBundle.Store(1)
			} else {
				secretAtBundle.Store(2)
			}
		}
	})
	probe := env.probe()
	if probe.Known || probe.Changed || probe.KnownNode != "" || probe.Fingerprint != env.fingerprint() || probe.ExpiresIn != 600 ||
		env.server.Counters.Password.Load()+env.server.Counters.Keyboard.Load()+env.server.Counters.PublicKey.Load() != 0 {
		t.Fatalf("探测：%+v，认证尝试 %d", probe, env.server.Counters.Password.Load())
	}
	recorder := env.request(http.MethodPost, "/api/cluster/nodes", env.addBody(probe), nil)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("添加：%d %s", recorder.Code, recorder.Body.String())
	}
	var added api.ClusterAddNodeResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &added); err != nil {
		t.Fatal(err)
	}
	id := added.NodeID
	record, progress := env.waitReady(id)

	for _, step := range progress.Steps {
		if step.State != fleet.StepDone && !(step.State == fleet.StepSkipped && step.Note != "") {
			t.Fatalf("第 %s 步为 %s（%s）", step.Name, step.State, step.Note)
		}
	}
	if secretAtBundle.Load() != 1 {
		t.Fatalf("verify-key 完成之后、bundle 之前密码应已清零（%d）", secretAtBundle.Load())
	}
	sleep, _ := os.ReadFile(filepath.Join(env.bundleDir, "aistudio2api-src"))
	if record.ControllerIP != "127.0.0.1" || !record.KeyInstalled || !record.RootSetupDone || !record.FingerprintVerified ||
		record.NodePort != env.nodePort || record.BinarySHA256 != sha256HexForTest(sleep) || record.Arch == "" || record.CPUs <= 0 ||
		record.MemTotalMB != 32<<10 ||
		record.AuthorizedKeys != ".ssh/authorized_keys" || !record.RestrictFrom {
		t.Fatalf("节点记录：%+v", record)
	}
	secretsDir := filepath.Join(env.dir, clusterSecretsDir)
	expectFileMode(t, secretsDir, true, 0o700)
	expectFileMode(t, filepath.Join(secretsDir, clusterNodeSecretsDir), true, 0o700)
	expectFileMode(t, env.f.secretsPath(id), false, 0o600)
	expectFileMode(t, filepath.Join(secretsDir, fleet.ControllerKeyFile), false, 0o600)
	expectFileMode(t, filepath.Join(env.dir, clusterKnownHostsFile), false, 0o600)
	expectFileMode(t, env.f.provisionPath(id), false, 0o600)
	if known, _, err := env.f.knownHosts.Lookup(env.server.Addr, env.server.HostKeys()[0]); err != nil || !known {
		t.Fatalf("known_hosts 应钉着主机密钥：%v %v", known, err)
	}

	want := []string{"status", "install-bundle", "write-env", "write-node-json", "write-launch-env", "enable", "start", "status",
		"check-deps", "read-admin-token", "check-deps"}
	if got := collapseStatus(env.verbList()); !slices.Equal(got, want) {
		t.Fatalf("分发器收到的命令：%q", got)
	}

	var secrets cluster.NodeSecrets
	if exists, err := cluster.ReadJSON(env.f.secretsPath(id), &secrets); err != nil || !exists {
		t.Fatal(err)
	}
	identity, _ := env.nodeIdentity()
	if secrets.AdminToken() != env.adminToken || identity.NodeToken != secrets.NodeToken() || identity.NodeID != id ||
		identity.ControllerID != env.controller.controllerID() {
		t.Fatal("节点秘密或 node.json 不对")
	}
	controllerCfg, err := config.Load(".env")
	if err != nil {
		t.Fatal(err)
	}
	nodeCfg, err := nodeConfigFor(controllerCfg, record, secrets)
	if err != nil {
		t.Fatal(err)
	}
	wantEnv, err := nodeCfg.RenderEnv()
	if err != nil {
		t.Fatal(err)
	}
	gotEnv, err := os.ReadFile(filepath.Join(env.install, ".env"))
	if err != nil || !bytes.Equal(gotEnv, wantEnv) {
		t.Fatalf("节点的 .env 与 nodeConfigFor 的不同（%v）", err)
	}
	text := string(gotEnv)
	if !strings.Contains(text, "\nLISTEN_ADDR=127.0.0.1:"+strconv.Itoa(env.nodePort)+"\n") || strings.Contains(text, "CLUSTER_BROWSER") ||
		strings.Contains(text, "CLUSTER_MEM") || regexp.MustCompile(`(?m)^ADMIN_PASSWORD=.+$`).MatchString(text) ||
		!strings.Contains(text, "CLUSTER_MODE=node\n") || !strings.Contains(text, "WAA_BACKEND=camoufox\n") {
		t.Fatalf("节点的 .env 不对：%s", text)
	}

	env.mu.Lock()
	installed := env.installedKey
	env.mu.Unlock()
	if !strings.Contains(installed, `from="127.0.0.1"`) || !strings.Contains(installed, `permitopen="127.0.0.1:`+strconv.Itoa(env.nodePort)+`"`) ||
		!strings.HasPrefix(installed, `command="`+fleet.DispatcherPath+`",restrict,`) {
		t.Fatalf("装上的密钥行：%q", installed)
	}
	install := slices.IndexFunc(env.stubCalls(), func(call []string) bool { return call[0] == "apt-get" && slices.Contains(call, "install") })
	if install < 0 || !slices.Contains(env.stubCalls()[install], "fonts-noto-cjk") || slices.Contains(env.stubCalls()[install], "fonts-dejavu-core") {
		t.Fatal("root 装机脚本应额外安装主控有、节点没有的字体包")
	}

	if lines := env.logs("集群主控：开始装机"); !slices.Equal(lines, []string{clusterLogProvisionStarted("n1", id)}) {
		t.Fatalf("L33：%q", lines)
	}
	if lines := env.logs("集群主控：装机完成"); len(lines) != 1 || !strings.HasPrefix(lines[0], "集群主控：装机完成，节点就绪 | 节点=n1 | 用时=") {
		t.Fatalf("L35：%q", lines)
	}
	if lines := env.logs("集群主控：装机失败"); len(lines) != 0 {
		t.Fatalf("不应有 L34：%q", lines)
	}
	if lines := env.logs("集群主控：已生成主控密钥"); len(lines) != 1 {
		t.Fatalf("第一次添加应生成主控密钥（L32）：%q", lines)
	}
	if !env.hasAudit("node.add", id, "ok") || !env.hasAudit("node.provision", id, "ok") ||
		env.hasAudit("node.fingerprint-unverified", id, "ok") {
		t.Fatalf("审计：%+v", env.auditEntries())
	}
	if entries := env.auditEntries(); entries[0].From != "127.0.0.1" {
		t.Fatalf("node.add 的来源：%+v", entries[0])
	}
	env.mu.Lock()
	events := slices.Clone(env.events)
	env.mu.Unlock()
	if !slices.ContainsFunc(events, func(event api.AdminEvent) bool {
		data, _ := event.Data.(clusterEventData)
		return event.Type == "cluster" && data.NodeID == id && data.Kind == "provision"
	}) {
		t.Fatal("应发 cluster 的装机事件")
	}
	waitFleetState(t, env.f, id, cluster.NodeStateReady)
	if env.server.Counters.PtyReq.Load() != 0 || env.server.Counters.PasswordLineExecuted.Load() != 0 {
		t.Fatal("root 会话不应要 PTY、密码行不应交给 bash")
	}

	// 提交 7：connect 一步下发浏览器 nice（默认 5）并同步一次设置。节点的 .env 就是按主控的配置写的（假节点的 /api/config 按它现算，
	// 与真的节点相同）：没有要改的，不 PUT；之后状态里回显 5，不再下发。轮询协程连上之后再同步一次（重新连上，D48）：容量按状态里的
	// 机器指标（假节点报 8 核）算，与预检读到的核数（测试机的 nproc）相同时同样不 PUT，不同时只改各号池的上限
	if done := connectDone.Load(); done == nil || *done != "ok" {
		t.Fatalf("connect 一步之后应已下发 nice 5、同步过一次：%v", done)
	}
	connect := progress.Steps[provisionStepIndex(fleet.StepConnect)]
	output := strings.Join(connect.Output, "\n")
	if !strings.Contains(output, "已下发浏览器优先级：nice=5") || !strings.Contains(output, "设置与主控一致，不用同步") ||
		len(connect.Warnings) != 0 {
		t.Fatalf("connect 一步：%q %q", connect.Output, connect.Warnings)
	}
	fleetNode := lookupNode(t, env.f, id)
	if !waitUntil(10*time.Second, func() bool {
		last := fleetNode.syncNodeDTO()
		return last != nil && last.Reason == clusterSyncReasonReconnect
	}) {
		t.Fatalf("轮询协程连上之后应同步一次：%+v", fleetNode.syncNodeDTO())
	}
	env.mu.Lock()
	niceSends, puts := slices.Clone(env.niceSends), len(env.configPuts)
	env.mu.Unlock()
	last := fleetNode.syncNodeDTO()
	switch {
	case !slices.Equal(niceSends, []int{5}):
		t.Fatalf("nice 应只下发一次 5：%v", niceSends)
	case !last.OK || last.RestartRequired:
		t.Fatalf("重新连上之后的同步：%+v", last)
	case record.CPUs == 8 && (puts != 0 || len(last.Changed) != 0):
		t.Fatalf("核数相同时不应 PUT：%d 次，%q", puts, last.Changed)
	case record.CPUs != 8 && (puts != 1 || len(last.Changed) == 0 ||
		slices.ContainsFunc(last.Changed, func(key string) bool { return !slices.Contains(syncCapacityKeys, key) })):
		t.Fatalf("核数不同时只应改各号池的上限：%d 次，%q", puts, last.Changed)
	}
}

// sha256HexForTest 返回 data 的 sha256（十六进制，运行时算）
func sha256HexForTest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// TestProvisionRetryResumes 重试（规格测试 7）：start 的桩失败一次 → 不带密码重试从 start 续跑（之前做完的步骤不重跑，没有新的 root
// 登录），带上的用不着的密码在返回之前清零；apt-get 的桩失败（root 装机脚本失败）→ 不带密码重试 409 cluster_password_required，带上
// 密码从 login 重跑（M36）
func TestProvisionRetryResumes(t *testing.T) {
	t.Run("不要 root 的一步", testRetryWithoutRoot)
	t.Run("要 root 的一步", testRetryWithRoot)
}

// testRetryWithoutRoot 为 TestProvisionRetryResumes 的前一半：start 失败之后不带密码续跑
func testRetryWithoutRoot(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	var retried atomic.Pointer[api.ClusterRetryInput]
	env.f.retryHook = func(input *api.ClusterRetryInput) { retried.Store(input) }

	writeProvisionFile(t, filepath.Join(env.ctlControl, "start-fail-once"), "", 0o644)
	id := env.add(nil)
	failed := env.waitFailed(id, fleet.StepStart, fleet.CategoryStartFailed)
	if !strings.Contains(failed.Error, "start") {
		t.Fatalf("start 失败的原因：%q", failed.Error)
	}
	if lines := env.logs("集群主控：装机失败"); len(lines) != 1 || lines[0] != clusterLogProvisionFailed("n1", fleet.StepStart, failed.Error) {
		t.Fatalf("L34：%q", lines)
	}
	_, before := env.waitDone(id)
	logins := env.commandsWith("bash -s")
	// 不要 root 的重试：多带的密码由处理函数清零，装机协程从不拿着它（start 之前看 run.secret）
	var held atomic.Bool
	env.setHook(func(_ context.Context, run *provisionRun, step string) {
		if step == fleet.StepStart && !run.secret.Empty() {
			held.Store(true)
		}
	})
	env.resetOp(id)
	recorder := env.retry(id, map[string]any{"password": env.password})
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("重试：%d %s", recorder.Code, recorder.Body.String())
	}
	if input := retried.Load(); input == nil || !input.Password.Empty() {
		t.Fatal("用不着的密码应在返回之前清零")
	}
	_, after := env.waitReady(id)
	for index := 0; index < provisionStepIndex(fleet.StepStart); index++ {
		if !after.Steps[index].Started.Equal(before.Steps[index].Started) {
			t.Fatalf("第 %s 步不应重跑", after.Steps[index].Name)
		}
	}
	if env.commandsWith("bash -s") != logins || !env.hasAudit("node.retry", id, "ok") {
		t.Fatal("不要 root 的重试不应重新登录，应写审计 node.retry")
	}
	if held.Load() {
		t.Fatal("不要 root 的重试，装机协程不应拿着密码")
	}
	if lines := env.logs("集群主控：开始装机"); len(lines) != 2 {
		t.Fatalf("重试应再写一次 L33：%q", lines)
	}

}

// testRetryWithRoot 为 TestProvisionRetryResumes 的后一半：root 装机脚本失败，重试要密码，从 login 重跑
func testRetryWithRoot(t *testing.T) {
	env2 := newProvisionEnv(t, provisionEnvOptions{})
	env2.controlFile("apt-get.exit", "100")
	id := env2.add(nil)
	failed := env2.waitFailed(id, fleet.StepRootSetup, fleet.CategoryRootScript)
	if !strings.Contains(failed.Error, "apt-update") {
		t.Fatalf("root 装机脚本失败的原因：%q", failed.Error)
	}
	env2.resetOp(id)
	expectError(t, "不带密码", env2.retry(id, map[string]any{}), http.StatusConflict, "cluster_password_required")
	if err := os.Remove(filepath.Join(env2.control, "apt-get.exit")); err != nil {
		t.Fatal(err)
	}
	logins := env2.commandsWith("bash -s")
	if recorder := env2.retry(id, map[string]any{"password": env2.password}); recorder.Code != http.StatusAccepted {
		t.Fatalf("带密码重试：%d %s", recorder.Code, recorder.Body.String())
	}
	env2.waitReady(id)
	if env2.commandsWith("bash -s") <= logins {
		t.Fatal("要 root 的重试应从 login 重新登录")
	}
}

// TestProvisionInterruptedByDisable 装机时关闭主控模式（规格测试 8）：root-setup 之前被回调拦住，PUT /api/cluster/settings
// {"mode":"off"} → 这一步记为被中断、记录改为装机失败、密码清零、节点管理的协程全部退出；关闭主控模式写进 state.json（disabled_at）
// 之后不再有 state.json 的写入（M40：节点管理在登记协程与 markDisabled 之前停）
func TestProvisionInterruptedByDisable(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	// 拦住时复制一份 SecretBytes（与原值共用装着密码的那一格）：关闭之后它也要为空，即原来那份密码的缓冲真的清零了
	entered := make(chan *provisionRun, 1)
	var original cluster.SecretBytes
	env.setHook(func(ctx context.Context, run *provisionRun, step string) {
		if step == fleet.StepRootSetup {
			original = *run.secret
			entered <- run
			<-ctx.Done()
		}
	})
	var writesMu sync.Mutex
	var writes []bool
	env.controller.onStateWrite = func(state cluster.ControllerState) {
		writesMu.Lock()
		writes = append(writes, state.DisabledAt != nil)
		writesMu.Unlock()
	}
	id := env.add(nil)
	var run *provisionRun
	select {
	case run = <-entered:
	case <-time.After(time.Minute):
		t.Fatal("装机没有走到 root-setup")
	}
	if original.Empty() {
		t.Fatal("root-setup 之前应还拿着密码")
	}
	if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
		t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
	}
	if running := env.f.running.Load(); running != 0 {
		t.Fatalf("关闭之后节点管理的协程应全部退出：%d", running)
	}
	if !run.secret.Empty() || !original.Empty() {
		t.Fatal("被中断的装机应清零密码（原来那份密码的缓冲）")
	}
	progress, _, err := fleet.ReadProgress(env.f.provisionPath(id))
	if err != nil {
		t.Fatal(err)
	}
	if _, failed, ok := progress.FirstFailed(); !ok || failed.Name != fleet.StepRootSetup || failed.Category != fleet.CategoryInterrupted {
		t.Fatalf("root-setup 应记为被中断：%+v", failed)
	}
	state, _, err := cluster.ReadControllerState(filepath.Join(env.dir, cluster.ControllerStateFile))
	if err != nil {
		t.Fatal(err)
	}
	records, _ := state.NodeRecords()
	if state.DisabledAt == nil || records[id].State != cluster.NodeRecordProvisionFailed {
		t.Fatalf("state.json：disabled_at=%v 记录 %s", state.DisabledAt, records[id].State)
	}
	writesMu.Lock()
	defer writesMu.Unlock()
	disabled := slices.Index(writes, true)
	if disabled < 0 || disabled != len(writes)-1 {
		t.Fatalf("记下关闭主控模式之后不应再写 state.json：%v", writes)
	}
}

// sentinelForms 返回秘密的各种写法（D54：原文、两种 URL 转义、JSON 转义（转义与不转义 HTML 字符）、shell 单引号写法、base64）
func sentinelForms(secret string) []string {
	forms := []string{secret, url.QueryEscape(secret), url.PathEscape(secret)}
	escaped, _ := json.Marshal(secret)
	forms = append(forms, strings.Trim(string(escaped), `"`))
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(secret)
	forms = append(forms, strings.Trim(strings.TrimSpace(buffer.String()), `"`), strings.ReplaceAll(secret, "'", `'\''`))
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		forms = append(forms, encoding.EncodeToString([]byte(secret)))
	}
	return forms
}

// expectNoSentinel 断言整个临时目录（主控的工作目录与节点一侧的临时目录）、日志、事件、接口回答与 sshtest 的记录里都没有秘密的
// 任何一种写法
func (env *provisionEnv) expectNoSentinel(secret string) {
	t := env.t
	t.Helper()
	forms := sentinelForms(secret)
	check := func(where string, data []byte) {
		t.Helper()
		for _, form := range forms {
			if bytes.Contains(data, []byte(form)) {
				t.Fatalf("%s 里有密码（%q 的写法）", where, form)
			}
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{cwd, env.base} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type().IsRegular() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				check(path, data)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check("日志", []byte(strings.Join(serviceLogMessages(env.manager.requests), "\n")))
	env.mu.Lock()
	events, _ := json.Marshal(env.events)
	bodies := strings.Join(env.bodies, "\n")
	env.mu.Unlock()
	check("事件", events)
	check("接口回答", []byte(bodies))
	check("sshtest 的记录", []byte(strings.Join(append(env.server.Commands(), env.server.Requests()...), "\n")))
	if env.server.Counters.PasswordLineExecuted.Load() != 0 || env.server.Counters.PtyReq.Load() != 0 {
		t.Fatal("密码行不应交给 bash，root 会话不应要 PTY")
	}
}

// TestProvisionSentinelNeverPersisted 带特殊字符的哨兵密码（§0.9 第 9 项，规格测试 9）走完五种情形：root 且服务器把 stdin 原样写进
// stderr；先错一次密码再重试；非 root 免密 sudo；非 root 要密码的 sudo；sudoers 只放行 bash 的非 root。之后整个临时目录、日志、事件、
// 接口回答与 sshtest 的记录里都没有密码的任何一种写法，“密码行被 bash 执行”为 0；每次 login 之前装机的打码器都登记了这一次的密码
func TestProvisionSentinelNeverPersisted(t *testing.T) {
	sentinel := `sentinel PW;$(x)'"\é<&>%-` + randomHexForTest(t, 8)
	for _, test := range []struct {
		name    string
		options provisionEnvOptions
		wrong   bool
	}{
		{"root 回显 stdin", provisionEnvOptions{echoStdin: true}, false},
		{"先错一次", provisionEnvOptions{}, true},
		{"免密 sudo", provisionEnvOptions{sudo: sshtest.SudoNoPasswd}, false},
		{"要密码的 sudo", provisionEnvOptions{sudo: sshtest.SudoPassword}, false},
		{"只放行 bash", provisionEnvOptions{sudo: sshtest.SudoNoPasswdBashOnly}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.options.password = sentinel
			env := newProvisionEnv(t, test.options)
			// 每次 login 之前直接核对打码器登记了这一次的密码（各种写法都打码）：密码没有模式兜底，登记是唯一一道防线（§0.9 第 6 项）
			var logins, leaked atomic.Int32
			env.setHook(func(_ context.Context, run *provisionRun, step string) {
				if step != fleet.StepLogin {
					return
				}
				expected := sentinel
				if logins.Add(1) == 1 && test.wrong {
					expected = sentinel + "-wrong"
				}
				for _, form := range sentinelForms(expected) {
					if strings.Contains(run.redactor.RedactString("x "+form+" y"), form) {
						leaked.Add(1)
					}
				}
			})
			if test.wrong {
				id := env.add(func(body map[string]any) { body["password"] = sentinel + "-wrong" })
				env.waitFailed(id, fleet.StepLogin, fleet.CategoryAuthFailed)
				env.resetOp(id)
				if recorder := env.retry(id, map[string]any{"password": sentinel}); recorder.Code != http.StatusAccepted {
					t.Fatalf("重试：%d %s", recorder.Code, recorder.Body.String())
				}
				env.waitReady(id)
			} else {
				env.waitReady(env.add(nil))
			}
			env.expectNoSentinel(sentinel)
			env.expectNoSentinel(sentinel + "-wrong")
			if logins.Load() == 0 || leaked.Load() != 0 {
				t.Fatalf("打码器应登记 root 或 sudo 密码：login %d 次，没打码的写法 %d 种", logins.Load(), leaked.Load())
			}
		})
	}
}

// TestProxySecretsRedacted 装机打码器里的代理凭据（D54）：PROXY 与 IP 池地址的密码带 @、#、空格时，规范化之后的 URL 里是百分号
// 编码的写法；原文与它的各种写法（两种 URL 转义、JSON 转义、shell 单引号、base64）同样要打码，冒号写法与 URL 写法、IP 池占位符都一样
func TestProxySecretsRedacted(t *testing.T) {
	user := "user-" + randomHexForTest(t, 4)
	password := "p@ss#w0 rd-" + randomHexForTest(t, 4)
	userinfo := url.UserPassword(user, password).String()
	for _, test := range []struct {
		name string
		cfg  func(*config.Config)
	}{
		{"PROXY 冒号写法", func(cfg *config.Config) { cfg.Proxy = "proxy.example.com:8000:" + user + ":" + password }},
		{"PROXY URL 写法", func(cfg *config.Config) { cfg.Proxy = "http://" + userinfo + "@proxy.example.com:8000" }},
		{"IP 池占位符", func(cfg *config.Config) {
			cfg.ProxyPool.URL = "http://" + url.UserPassword(user+"-"+config.ProxyPoolSessionPlaceholder, password).String() +
				"@pool.example.com:9000"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var cfg config.Config
			test.cfg(&cfg)
			for _, value := range []string{cfg.Proxy, cfg.ProxyPool.URL} {
				if _, err := config.NormalizeProxy(value); value != "" && err != nil {
					t.Fatalf("代理地址应能规范化：%v", err)
				}
			}
			redactor := &cluster.Redactor{}
			addProxySecrets(redactor, cfg)
			for _, form := range append(sentinelForms(password), user+":"+password) {
				if out := redactor.RedactString("前 " + form + " 后"); strings.Contains(out, form) {
					t.Fatalf("代理密码的写法 %q 没有打码：%q", form, out)
				}
			}
		})
	}
}

// TestProvisionInjectionRejected 注入表（SEC5，规格测试 10）：经接口的地址、端口、登录用户、名称、安装目录与指纹带 ;、$(、反引号、
// ..、换行、空格、引号时一律 400 cluster_node_input，什么也没连（sshtest 的计数为 0）、没有记录、没有文件
func TestProvisionInjectionRejected(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	for _, host := range []string{"a;b", "$(id)", "`id`", "127.0.0.1\nx", "node1 .example.com", "../x", `"x"`} {
		recorder := env.request(http.MethodPost, "/api/cluster/nodes/probe", map[string]any{"host": host, "ssh_port": 22}, nil)
		expectError(t, "地址 "+strconv.Quote(host), recorder, http.StatusBadRequest, "cluster_node_input")
		if strings.Contains(recorder.Body.String(), host) {
			t.Fatalf("错误回显了输入：%s", recorder.Body.String())
		}
	}
	for _, port := range []int{0, -1, 65536} {
		expectError(t, "端口", env.request(http.MethodPost, "/api/cluster/nodes/probe", map[string]any{"host": "node1.example.com",
			"ssh_port": port}, nil), http.StatusBadRequest, "cluster_node_input")
	}
	fingerprint := env.fingerprint()
	base := func() map[string]any {
		return map[string]any{"probe_id": "p-0123456789abcdef", "fingerprint_confirmed": fingerprint, "expected_fingerprint": fingerprint,
			"user": "root", "password": "x"}
	}
	cases := map[string]func(map[string]any){
		"安装目录带 ;":     func(b map[string]any) { b["install_dir"] = "/opt/a;b" },
		"安装目录带 $(":    func(b map[string]any) { b["install_dir"] = "/opt/$(id)" },
		"安装目录带反引号":    func(b map[string]any) { b["install_dir"] = "/opt/`id`" },
		"安装目录带 ..":    func(b map[string]any) { b["install_dir"] = "/opt/../etc" },
		"安装目录带换行":     func(b map[string]any) { b["install_dir"] = "/opt/a\nb" },
		"安装目录带空格":     func(b map[string]any) { b["install_dir"] = "/opt/a b" },
		"安装目录不在白名单":   func(b map[string]any) { b["install_dir"] = "/usr/local/sbin" },
		"名称带引号":       func(b map[string]any) { b["name"] = `n"1` },
		"名称带单引号":      func(b map[string]any) { b["name"] = "n'1" },
		"名称带竖线":       func(b map[string]any) { b["name"] = "n|1" },
		"用户带 ;":       func(b map[string]any) { b["user"] = "root;id" },
		"用户带 $(":      func(b map[string]any) { b["user"] = "$(id)" },
		"确认的指纹带换行":    func(b map[string]any) { b["fingerprint_confirmed"] = fingerprint[:20] + "\n" + fingerprint[20:] },
		"预期的指纹带命令替换":  func(b map[string]any) { b["expected_fingerprint"] = "SHA256:$(id)" },
		"容量覆盖值超过 512": func(b map[string]any) { b["capacity_override"] = 513 },
		"没有密码":        func(b map[string]any) { delete(b, "password") },
	}
	for name, change := range cases {
		body := base()
		change(body)
		recorder := env.request(http.MethodPost, "/api/cluster/nodes", body, nil)
		expectError(t, name, recorder, http.StatusBadRequest, "cluster_node_input")
	}
	counters := &env.server.Counters
	if counters.None.Load()+counters.Password.Load()+counters.Keyboard.Load()+counters.PublicKey.Load()+counters.Handshakes.Load() != 0 {
		t.Fatal("注入的输入不应连接节点")
	}
	if records := env.controller.nodeRecords(); len(records) != 0 {
		t.Fatalf("不应有节点记录：%v", records)
	}
	for _, name := range []string{clusterSecretsDir, clusterKnownHostsFile, clusterNodesDir, fleet.AuditFile} {
		if _, err := os.Lstat(filepath.Join(env.dir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("不应有 %s：%v", name, err)
		}
	}
}

// probeClock 为可以拨动的时钟（探测结果的过期）
type probeClock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (clock *probeClock) now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return time.Now().Add(clock.offset)
}

func (clock *probeClock) advance(d time.Duration) {
	clock.mu.Lock()
	clock.offset += d
	clock.mu.Unlock()
}

// TestProbeAPI 探测（规格测试 11）：只做密钥交换（认证计数为 0）；known、changed 按 known_hosts；600 秒之后（注入的时钟走 601 秒）
// 添加 409 cluster_probe_expired；至多留 32 条（第 33 次之后第一条过期）；不放行回环地址时 127.0.0.1、主控网卡上的地址 → 400
// cluster_target_local（M40e），读不出网卡的地址时一律拒绝；主机密钥与主控本机 sshd 的相同（NAT 连回主控）→ 400；另一台主机密钥相同
// 的节点 → same_key_as，同一地址 → known_node
func TestProbeAPI(t *testing.T) {
	t.Run("探测", testProbeStore)
	t.Run("本机地址", testProbeTargetLocal)
	t.Run("主控本机的主机密钥", testProbeControllerHostKey)
}

// testProbeStore 为 TestProbeAPI 的探测、过期、上限、known/changed 与 same_key_as
func testProbeStore(t *testing.T) {
	clock := &probeClock{}
	env := newProvisionEnv(t, provisionEnvOptions{fleet: func(f *clusterFleet) { f.now = clock.now }})
	probe := env.probe()
	counters := &env.server.Counters
	if counters.None.Load()+counters.Password.Load()+counters.Keyboard.Load()+counters.PublicKey.Load()+counters.Handshakes.Load() != 0 {
		t.Fatal("探测不应发送任何凭据")
	}
	if probe.Known || probe.Changed || probe.KeyType != ssh.KeyAlgoED25519 || !strings.HasPrefix(probe.ProbeID, "p-") ||
		probe.Addr != env.server.Addr {
		t.Fatalf("探测：%+v", probe)
	}
	clock.advance(601 * time.Second)
	expectError(t, "过期", env.request(http.MethodPost, "/api/cluster/nodes", env.addBody(probe), nil), http.StatusConflict,
		"cluster_probe_expired")

	first := env.probe()
	for range clusterProbeMax {
		env.probe()
	}
	expectError(t, "第 33 次之后第一条", env.request(http.MethodPost, "/api/cluster/nodes", env.addBody(first), nil), http.StatusConflict,
		"cluster_probe_expired")

	if err := env.f.knownHosts.Pin(env.server.Addr, env.server.HostKeys()[0]); err != nil {
		t.Fatal(err)
	}
	if again := env.probe(); !again.Known || again.Changed {
		t.Fatalf("钉住之后应为 known：%+v", again)
	}
	env.server.RotateHostKey()
	if again := env.probe(); again.Known || !again.Changed {
		t.Fatalf("换了主机密钥应为 changed：%+v", again)
	}

	// 另一台主机密钥相同的节点（同一镜像克隆的机器）与同一地址的已登记节点
	twin := sshtest.Start(t, sshtest.Options{HostKeys: []ssh.Signer{sshtest.NewSigner(t, ssh.KeyAlgoED25519)}})
	_, twinPort, _ := net.SplitHostPort(twin.Addr)
	port, _ := strconv.Atoi(twinPort)
	record := cluster.NodeRecord{Name: "香港-1", Host: "127.0.0.1", SSHPort: env.sshPort(), LoginUser: "root", InstallDir: clusterDefaultInstallDir,
		KeyType: ssh.KeyAlgoED25519, Fingerprint: ssh.FingerprintSHA256(twin.HostKeys()[0]), State: cluster.NodeRecordReady, AddedAt: time.Now()}
	if err := env.controller.addNodeRecord("n-0a1b2c3d", record); err != nil {
		t.Fatal(err)
	}
	recorder := env.request(http.MethodPost, "/api/cluster/nodes/probe", map[string]any{"host": "127.0.0.1", "ssh_port": port}, nil)
	var twinProbe api.ClusterProbeResult
	_ = json.Unmarshal(recorder.Body.Bytes(), &twinProbe)
	if recorder.Code != http.StatusOK || twinProbe.SameKeyAs != "香港-1" || twinProbe.KnownNode != "" {
		t.Fatalf("主机密钥相同：%d %s", recorder.Code, recorder.Body.String())
	}
	if again := env.probe(); again.KnownNode != "香港-1" || again.SameKeyAs != "" {
		t.Fatalf("同一地址：%+v", again)
	}

}

// testProbeTargetLocal 为 TestProbeAPI 的 D62（M40e）：不放行回环地址时探测 127.0.0.1、0.0.0.0、::1 与主控网卡上的地址（运行时从本机
// 网卡取）一律 400 cluster_target_local；读不出网卡的地址时 500 cluster_internal（不放行），连上之后的对端检查同样拒绝。什么也不连
// （拨号器换成只记次数、一律失败的假拨号器）
func testProbeTargetLocal(t *testing.T) {
	var dials atomic.Int32
	local := newProvisionEnv(t, provisionEnvOptions{keepLocalCheck: true, fleet: func(f *clusterFleet) {
		f.dialer = refusingDialer{count: &dials}
	}})
	before := local.server.Counters.Handshakes.Load() + local.server.Counters.None.Load()
	probeHost := func(host string) *httptest.ResponseRecorder {
		return local.request(http.MethodPost, "/api/cluster/nodes/probe", map[string]any{"host": host, "ssh_port": local.sshPort()}, nil)
	}
	expectError(t, "回环地址", probeHost("127.0.0.1"), http.StatusBadRequest, "cluster_target_local")
	expectError(t, "未指定地址", probeHost("0.0.0.0"), http.StatusBadRequest, "cluster_target_local")
	expectError(t, "IPv6 回环", probeHost("::1"), http.StatusBadRequest, "cluster_target_local")
	if after := local.server.Counters.Handshakes.Load() + local.server.Counters.None.Load(); after != before {
		t.Fatal("拒绝的地址不应连接")
	}

	own := ownInterfaceIP()
	if own == nil {
		t.Log("本机网卡上没有回环、链路本地之外的地址：跳过“主控网卡上的地址”与“读不出网卡的地址”")
		return
	}
	expectError(t, "主控网卡上的地址", probeHost(own.String()), http.StatusBadRequest, "cluster_target_local")
	local.f.interfaceAddrs = func() ([]net.Addr, error) { return nil, errors.New("测试：读不出网卡的地址") }
	expectError(t, "读不出网卡的地址", probeHost(own.String()), http.StatusInternalServerError, "cluster_internal")
	if dials.Load() != 0 {
		t.Fatalf("拒绝的地址不应拨号：%d", dials.Load())
	}
	// 连上之后的对端检查（主机名在检查之后改解析时）：读不出网卡的地址时同样拒绝并关掉连接
	conn := &remoteAddrConn{remote: &net.TCPAddr{IP: own, Port: local.sshPort()}}
	dialer := clusterTargetDialer{fleet: local.f, inner: connDialer{conn: conn}}
	if got, err := dialer.DialContext(context.Background(), "tcp", "node.example.com:22"); got != nil ||
		!errors.Is(err, errClusterTargetDialUnknown) || !conn.closed.Load() {
		t.Fatalf("对端检查：%v %v，关掉了 %v", got, err, conn.closed.Load())
	}
}

// ownInterfaceIP 返回本机网卡上第一个回环、链路本地、未指定之外的地址（没有时为 nil）
func ownInterfaceIP() net.IP {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, addr := range addrs {
		network, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ip := network.IP
		if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
			continue
		}
		return ip
	}
	return nil
}

// remoteAddrConn 为只有对端地址的假连接（对端检查的测试）
type remoteAddrConn struct {
	net.Conn
	remote net.Addr
	closed atomic.Bool
}

func (c *remoteAddrConn) RemoteAddr() net.Addr { return c.remote }

func (c *remoteAddrConn) Close() error {
	c.closed.Store(true)
	return nil
}

// connDialer 为返回给定连接的假拨号器
type connDialer struct {
	conn net.Conn
}

func (d connDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return d.conn, nil
}

// testProbeControllerHostKey 为 TestProbeAPI 的 NAT 连回主控：探测到的主机密钥与主控本机 sshd 的相同（公网 IP 经 NAT 连回主控自己，
// 地址不在网卡上）时，探测与添加都 400 cluster_target_local，不登记、不登录
func testProbeControllerHostKey(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	probe := env.probe()
	// 探测之后，主控本机的主机公钥目录里有了与节点相同的一把（测试的 hostKeyDir，不碰 /etc/ssh）
	writeProvisionFile(t, filepath.Join(env.hostKeyDir, "ssh_host_ed25519_key.pub"),
		string(ssh.MarshalAuthorizedKey(env.server.HostKeys()[0])), 0o644)
	recorder := env.request(http.MethodPost, "/api/cluster/nodes", env.addBody(probe), nil)
	expectError(t, "添加", recorder, http.StatusBadRequest, "cluster_target_local")
	if !strings.Contains(recorder.Body.String(), "主控本机的相同") {
		t.Fatalf("添加的原因：%s", recorder.Body.String())
	}
	expectError(t, "探测", env.request(http.MethodPost, "/api/cluster/nodes/probe",
		map[string]any{"host": "127.0.0.1", "ssh_port": env.sshPort()}, nil), http.StatusBadRequest, "cluster_target_local")
	if records := env.controller.nodeRecords(); len(records) != 0 || env.server.Counters.Password.Load() != 0 {
		t.Fatal("主机密钥与主控本机的相同时不应登记、不应登录")
	}
}

// TestFleetUnavailable 节点管理没有启动完或已经停止时（热开启、热关闭主控模式的一瞬间），添加与重试 503 cluster_fleet_unavailable：
// 不登记、不写 L33 与审计，关闭主控模式记下 disabled_at 之后不再写 state.json；重试多带的密码照样清零
func TestFleetUnavailable(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	var retried atomic.Pointer[api.ClusterRetryInput]
	env.f.retryHook = func(input *api.ClusterRetryInput) { retried.Store(input) }
	probe := env.probe()

	// 启动时处理已有的节点记录之前（serving 还没有置上）
	env.f.runMu.Lock()
	env.f.serving = false
	env.f.runMu.Unlock()
	expectError(t, "启动完之前添加", env.request(http.MethodPost, "/api/cluster/nodes", env.addBody(probe), nil),
		http.StatusServiceUnavailable, "cluster_fleet_unavailable")
	env.f.runMu.Lock()
	env.f.serving = true
	env.f.runMu.Unlock()

	// 停止之后（热关闭主控模式：stop 之后 markDisabled）
	var writesAfter atomic.Int32
	env.controller.onStateWrite = func(state cluster.ControllerState) {
		if state.DisabledAt != nil {
			writesAfter.Add(1)
		}
	}
	env.f.stop()
	if err := env.controller.markDisabled(); err != nil {
		t.Fatal(err)
	}
	writesAfter.Store(0)
	expectError(t, "停止之后添加", env.request(http.MethodPost, "/api/cluster/nodes", env.addBody(env.probe()), nil),
		http.StatusServiceUnavailable, "cluster_fleet_unavailable")
	expectError(t, "停止之后重试", env.retry("n-0a1b2c3d", map[string]any{"password": env.password}), http.StatusServiceUnavailable,
		"cluster_fleet_unavailable")
	if input := retried.Load(); input == nil || !input.Password.Empty() {
		t.Fatal("预约不到时重试带的密码也应在返回之前清零")
	}
	if records := env.controller.nodeRecords(); len(records) != 0 || writesAfter.Load() != 0 || len(env.auditEntries()) != 0 ||
		len(env.logs("集群主控：开始装机")) != 0 || env.server.Counters.Password.Load() != 0 {
		t.Fatalf("预约不到时不应登记、写 state.json、审计与 L33：记录 %d，写入 %d", len(records), writesAfter.Load())
	}
}

// TestAddFingerprintChecks 指纹的两步确认（规格测试 12）：没有预期指纹也没有勾选 → 400 cluster_fingerprint_unverified；确认的指纹与
// 探测的不同 → 409 cluster_fingerprint_mismatch（M39）；预期指纹不同 → 409 cluster_expected_fingerprint_mismatch；勾选“无法核对指纹”
// → 202，审计 node.fingerprint-unverified，就绪之后告警 fingerprint_unverified
func TestAddFingerprintChecks(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	other := ssh.FingerprintSHA256(sshtest.NewSigner(t, ssh.KeyAlgoED25519).PublicKey())

	body := env.addBody(env.probe())
	delete(body, "expected_fingerprint")
	expectError(t, "没有预期指纹", env.request(http.MethodPost, "/api/cluster/nodes", body, nil), http.StatusBadRequest,
		"cluster_fingerprint_unverified")
	body = env.addBody(env.probe())
	body["fingerprint_confirmed"] = other
	expectError(t, "确认的指纹不同", env.request(http.MethodPost, "/api/cluster/nodes", body, nil), http.StatusConflict,
		"cluster_fingerprint_mismatch")
	body = env.addBody(env.probe())
	body["expected_fingerprint"] = other
	expectError(t, "预期指纹不同", env.request(http.MethodPost, "/api/cluster/nodes", body, nil), http.StatusConflict,
		"cluster_expected_fingerprint_mismatch")
	if records := env.controller.nodeRecords(); len(records) != 0 || env.server.Counters.Password.Load() != 0 {
		t.Fatal("没有通过确认时不应登记、不应登录")
	}

	id := env.add(func(body map[string]any) {
		delete(body, "expected_fingerprint")
		body["fingerprint_unverified_ack"] = true
	})
	record, _ := env.waitReady(id)
	if record.FingerprintVerified || !env.hasAudit("node.fingerprint-unverified", id, "ok") {
		t.Fatalf("没有核对指纹：记录 %v，审计 %+v", record.FingerprintVerified, env.auditEntries())
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		node, _ := env.f.lookup(id)
		if slices.ContainsFunc(node.live.snapshot().Alerts, func(alert clusterNodeAlert) bool {
			return alert.Code == clusterAlertFingerprintUnverify
		}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("应有告警 fingerprint_unverified")
		}
		time.Sleep(20 * time.Millisecond)
	}
	expectError(t, "同一台再添加", env.request(http.MethodPost, "/api/cluster/nodes", env.addBody(env.probe()), nil), http.StatusConflict,
		"cluster_node_exists")
}

// TestAddHostKeyChangedBeforeLogin 探测之后、添加之前节点换了主机密钥（规格测试 13）：钉住的是确认过的旧密钥，login 严格比对失败
// （host_key_changed），服务器一次认证尝试也没有收到（M32：先钉住再登录）
func TestAddHostKeyChangedBeforeLogin(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	probe := env.probe()
	body := env.addBody(probe)
	env.server.RotateHostKey()
	recorder := env.request(http.MethodPost, "/api/cluster/nodes", body, nil)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("添加：%d %s", recorder.Code, recorder.Body.String())
	}
	var added api.ClusterAddNodeResult
	_ = json.Unmarshal(recorder.Body.Bytes(), &added)
	env.waitFailed(added.NodeID, fleet.StepLogin, fleet.CategoryHostKeyChanged)
	counters := &env.server.Counters
	if counters.None.Load()+counters.Password.Load()+counters.Keyboard.Load()+counters.PublicKey.Load() != 0 {
		t.Fatal("主机密钥变了时不应发送任何凭据")
	}
	// 重试要重新探测并确认指纹
	env.resetOp(added.NodeID)
	expectError(t, "不重新探测", env.retry(added.NodeID, map[string]any{"password": env.password}), http.StatusConflict,
		"cluster_host_key_changed")
}

// readyNode 添加一台节点并等它就绪、轮询协程按就绪查询
func (env *provisionEnv) readyNode() string {
	env.t.Helper()
	id := env.add(nil)
	env.waitReady(id)
	waitFleetState(env.t, env.f, id, cluster.NodeStateReady)
	return id
}

// TestHostKeyChangedAfterPin 就绪的节点换了主机密钥（规格测试 14）：轮询协程重连时被拒绝 → 主机密钥变了、L39 一次；重试不带新探测
// → 409 cluster_host_key_changed；有新探测与确认但没有预期指纹 → 409 cluster_expected_fingerprint_required（M40a）；探测的是别的地址
// → 409 cluster_probe_wrong_host；没有密码 → 409 cluster_password_required；都有（探测换一种写法：IPv4 映射的 IPv6）→ 按记录的写法
// 重新钉住（known_hosts 只有一行）、root 的几步重跑、connect 完成、就绪，L53、审计 node.repin（新旧指纹）
func TestHostKeyChangedAfterPin(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	id := env.readyNode()
	old := env.fingerprint()
	env.server.RotateHostKey()
	env.server.DropConnections()
	waitFleetState(t, env.f, id, cluster.NodeStateHostKeyChanged)
	if lines := env.logs("集群：节点 n1 的主机密钥与登记的不同"); len(lines) != 1 {
		t.Fatalf("L39：%q", lines)
	}
	env.resetOp(id)
	expectError(t, "不带探测", env.retry(id, map[string]any{"password": env.password}), http.StatusConflict, "cluster_host_key_changed")
	probe := env.probe()
	expectError(t, "没有预期指纹", env.retry(id, map[string]any{"password": env.password, "probe_id": probe.ProbeID,
		"fingerprint_confirmed": probe.Fingerprint}), http.StatusConflict, "cluster_expected_fingerprint_required")
	other := sshtest.Start(t, sshtest.Options{})
	_, otherPort, _ := net.SplitHostPort(other.Addr)
	port, _ := strconv.Atoi(otherPort)
	recorder := env.request(http.MethodPost, "/api/cluster/nodes/probe", map[string]any{"host": "127.0.0.1", "ssh_port": port}, nil)
	var wrong api.ClusterProbeResult
	_ = json.Unmarshal(recorder.Body.Bytes(), &wrong)
	expectError(t, "别的地址", env.retry(id, map[string]any{"password": env.password, "probe_id": wrong.ProbeID,
		"fingerprint_confirmed": wrong.Fingerprint, "expected_fingerprint": wrong.Fingerprint}), http.StatusConflict, "cluster_probe_wrong_host")
	expectError(t, "没有密码", env.retry(id, map[string]any{"probe_id": probe.ProbeID, "fingerprint_confirmed": probe.Fingerprint,
		"expected_fingerprint": env.fingerprint()}), http.StatusConflict, "cluster_password_required")
	// 换一种写法（IPv4 映射的 IPv6）探测同一地址：known、changed 按记录的写法查；重新钉住的也是记录的写法（之后的连接都拨记录的地址，
	// known_hosts 按写法逐字节匹配）
	mapped := env.probeAt("::ffff:127.0.0.1")
	if mapped.KnownNode != "n1" || mapped.Known || !mapped.Changed || mapped.Fingerprint != env.fingerprint() {
		t.Fatalf("换一种写法探测：%+v", mapped)
	}
	rootRuns := env.commandsWith("bash -s")
	recorder = env.retry(id, map[string]any{"password": env.password, "probe_id": mapped.ProbeID, "fingerprint_confirmed": mapped.Fingerprint,
		"expected_fingerprint": env.fingerprint()})
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("重新确认：%d %s", recorder.Code, recorder.Body.String())
	}
	record, progress := env.waitReady(id)
	if record.Fingerprint != env.fingerprint() || !record.FingerprintVerified || env.commandsWith("bash -s") <= rootRuns ||
		progress.Steps[provisionStepIndex(fleet.StepConnect)].State != fleet.StepDone {
		t.Fatalf("重新确认之后：%+v", record)
	}
	if known, _, _ := env.f.knownHosts.Lookup(env.server.Addr, env.server.HostKeys()[0]); !known {
		t.Fatal("应重新钉住新的主机密钥")
	}
	if data, err := os.ReadFile(filepath.Join(env.dir, clusterKnownHostsFile)); err != nil || strings.Count(string(data), "\n") != 1 {
		t.Fatalf("known_hosts 应只有记录地址的一行：%v %d", err, strings.Count(string(data), "\n"))
	}
	if lines := env.logs("集群：节点 n1 的主机密钥已重新确认"); !slices.Equal(lines, []string{clusterLogNodeRepinned("n1", old, env.fingerprint())}) {
		t.Fatalf("L53：%q", lines)
	}
	if !slices.ContainsFunc(env.auditEntries(), func(entry fleet.Entry) bool {
		return entry.Action == "node.repin" && entry.OldFingerprint == old && entry.NewFingerprint == env.fingerprint()
	}) {
		t.Fatalf("审计 node.repin：%+v", env.auditEntries())
	}
	waitFleetState(t, env.f, id, cluster.NodeStateReady)
}

// TestRepinThenLoginFails 重新确认指纹之后那一次装机在 connect 之前失败（密码输错，login auth_failed）：主机密钥已经钉住、确认过，
// 再重试只要密码（不再要求新探测与预期指纹），能就绪，L53 与审计 node.repin 只有第一次的一条；带着新探测再确认同一个指纹时同样不再写
// L53 与 node.repin（审计 node.reauthorize）；之后主机密钥又变了（login 被 known_hosts 拒绝、没有发任何凭据）时只带密码重试 →
// 409 cluster_host_key_changed，要新探测
func TestRepinThenLoginFails(t *testing.T) {
	// repinWrongPassword 让就绪的节点换主机密钥，带错误的密码重新确认指纹，等 login 失败；返回原来的指纹
	repinWrongPassword := func(env *provisionEnv, id string) string {
		t := env.t
		t.Helper()
		old := env.fingerprint()
		env.server.RotateHostKey()
		env.server.DropConnections()
		waitFleetState(t, env.f, id, cluster.NodeStateHostKeyChanged)
		probe := env.probe()
		env.resetOp(id)
		recorder := env.retry(id, map[string]any{"password": env.password + "-wrong", "probe_id": probe.ProbeID,
			"fingerprint_confirmed": probe.Fingerprint, "expected_fingerprint": env.fingerprint()})
		if recorder.Code != http.StatusAccepted {
			t.Fatalf("带错误的密码重新确认：%d %s", recorder.Code, recorder.Body.String())
		}
		env.waitFailed(id, fleet.StepLogin, fleet.CategoryAuthFailed)
		return old
	}
	// expectRepins 断言 L53 与审计 node.repin 各只有 old → 现在的指纹一条
	expectRepins := func(env *provisionEnv, old string) {
		t := env.t
		t.Helper()
		if lines := env.logs("集群：节点 n1 的主机密钥已重新确认"); !slices.Equal(lines, []string{clusterLogNodeRepinned("n1", old, env.fingerprint())}) {
			t.Fatalf("L53 应只有一行：%q", lines)
		}
		var repins []fleet.Entry
		for _, entry := range env.auditEntries() {
			if entry.Action == "node.repin" {
				repins = append(repins, entry)
			}
		}
		if len(repins) != 1 || repins[0].OldFingerprint != old || repins[0].NewFingerprint != env.fingerprint() {
			t.Fatalf("审计 node.repin 应只有一条：%+v", repins)
		}
	}
	t.Run("只带密码重试", func(t *testing.T) {
		env := newProvisionEnv(t, provisionEnvOptions{})
		id := env.readyNode()
		old := repinWrongPassword(env, id)
		env.resetOp(id)
		reauthorized := len(slices.DeleteFunc(env.auditEntries(), func(entry fleet.Entry) bool { return entry.Action != "node.reauthorize" }))
		if recorder := env.retry(id, map[string]any{"password": env.password}); recorder.Code != http.StatusAccepted {
			t.Fatalf("只带密码重试：%d %s", recorder.Code, recorder.Body.String())
		}
		record, _ := env.waitReady(id)
		if record.Fingerprint != env.fingerprint() || !record.FingerprintVerified {
			t.Fatalf("就绪之后的记录：%+v", record)
		}
		waitFleetState(t, env.f, id, cluster.NodeStateReady)
		expectRepins(env, old)
		if got := len(slices.DeleteFunc(env.auditEntries(), func(entry fleet.Entry) bool { return entry.Action != "node.reauthorize" })); got != reauthorized+1 {
			t.Fatalf("只带密码的重试应审计 node.reauthorize：%d → %d", reauthorized, got)
		}
		node, _ := env.f.lookup(id)
		node.live.mu.Lock()
		repinned := node.live.repinned
		node.live.mu.Unlock()
		if repinned != "" {
			t.Fatalf("重新授权连上之后应清掉重新钉住的指纹：%q", repinned)
		}
	})
	t.Run("带新探测再确认同一个指纹", func(t *testing.T) {
		env := newProvisionEnv(t, provisionEnvOptions{})
		id := env.readyNode()
		old := repinWrongPassword(env, id)
		again := env.probe()
		if !again.Known || again.Changed || again.KnownNode != "n1" {
			t.Fatalf("重新钉住之后探测：%+v", again)
		}
		env.resetOp(id)
		recorder := env.retry(id, map[string]any{"password": env.password, "probe_id": again.ProbeID,
			"fingerprint_confirmed": again.Fingerprint, "expected_fingerprint": env.fingerprint()})
		if recorder.Code != http.StatusAccepted {
			t.Fatalf("带新探测再确认：%d %s", recorder.Code, recorder.Body.String())
		}
		env.waitReady(id)
		waitFleetState(t, env.f, id, cluster.NodeStateReady)
		expectRepins(env, old)
	})
	t.Run("主机密钥又变了", func(t *testing.T) {
		env := newProvisionEnv(t, provisionEnvOptions{})
		id := env.readyNode()
		old := repinWrongPassword(env, id)
		middle := env.fingerprint()
		env.server.RotateHostKey()
		counters := &env.server.Counters
		attempts := func() int64 {
			return counters.None.Load() + counters.Password.Load() + counters.Keyboard.Load() + counters.PublicKey.Load()
		}
		before := attempts()
		env.resetOp(id)
		// 记录的指纹是上一次确认过的：只带密码照样受理，login 被 known_hosts 拒绝、不发任何凭据
		if recorder := env.retry(id, map[string]any{"password": env.password}); recorder.Code != http.StatusAccepted {
			t.Fatalf("只带密码重试：%d %s", recorder.Code, recorder.Body.String())
		}
		env.waitFailed(id, fleet.StepLogin, fleet.CategoryHostKeyChanged)
		if got := attempts(); got != before {
			t.Fatalf("主机密钥又变了时不应发送任何凭据：%d → %d", before, got)
		}
		env.resetOp(id)
		expectError(t, "主机密钥又变了之后只带密码", env.retry(id, map[string]any{"password": env.password}), http.StatusConflict,
			"cluster_host_key_changed")
		probe := env.probe()
		recorder := env.retry(id, map[string]any{"password": env.password, "probe_id": probe.ProbeID,
			"fingerprint_confirmed": probe.Fingerprint, "expected_fingerprint": env.fingerprint()})
		if recorder.Code != http.StatusAccepted {
			t.Fatalf("再重新确认：%d %s", recorder.Code, recorder.Body.String())
		}
		env.waitReady(id)
		waitFleetState(t, env.f, id, cluster.NodeStateReady)
		want := []string{clusterLogNodeRepinned("n1", old, middle), clusterLogNodeRepinned("n1", middle, env.fingerprint())}
		if lines := env.logs("集群：节点 n1 的主机密钥已重新确认"); !slices.Equal(lines, want) {
			t.Fatalf("L53：%q", lines)
		}
	})
}

// TestKeyRefusedReauthorize 节点拒绝了主控密钥（规格测试 14a）：sshtest 的 aistudio 换成别的公钥 → 主控密钥被拒绝、L55 一次；带密码
// 重试 → root 的几步重跑（重新装上密钥行）、就绪，审计 node.reauthorize。记录的 install_dir_state 跟着最近一次预检：第一次装机时安装目录
// 不存在（absent），重跑时是上次建好的（ours）
func TestKeyRefusedReauthorize(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	id := env.readyNode()
	if record, _ := env.controller.nodeRecord(id); record.InstallDirState != fleet.InstallDirAbsent {
		t.Fatalf("第一次装机时预检的安装目录状态：%q", record.InstallDirState)
	}
	env.server.SetUser(fleet.DefaultNodeUser, sshtest.User{AuthorizedKey: sshtest.NewSigner(t, ssh.KeyAlgoED25519).PublicKey()})
	env.server.DropConnections()
	waitFleetState(t, env.f, id, cluster.NodeStateKeyRefused)
	if lines := env.logs("集群：节点 n1 拒绝了主控密钥"); len(lines) != 1 {
		t.Fatalf("L55：%q", lines)
	}
	env.resetOp(id)
	expectError(t, "不带密码", env.retry(id, map[string]any{}), http.StatusConflict, "cluster_password_required")
	rootRuns := env.commandsWith("bash -s")
	if recorder := env.retry(id, map[string]any{"password": env.password}); recorder.Code != http.StatusAccepted {
		t.Fatalf("重新授权：%d %s", recorder.Code, recorder.Body.String())
	}
	env.waitReady(id)
	if env.commandsWith("bash -s") <= rootRuns || !env.hasAudit("node.reauthorize", id, "ok") {
		t.Fatal("重新授权应重跑 root 的几步并写审计 node.reauthorize")
	}
	if record, _ := env.controller.nodeRecord(id); record.InstallDirState != fleet.InstallDirOurs {
		t.Fatalf("重跑时预检的安装目录状态：%q", record.InstallDirState)
	}
	waitFleetState(t, env.f, id, cluster.NodeStateReady)
}

// TestFromRestriction 主控密钥绑定主控的地址（D52、D58，规格测试 14b）：默认带 from="127.0.0.1"、记录 controller_ip；会话里
// SSH_CONNECTION 的第一段不是 IP 时 login 失败、什么也没装；勾了“主控的公网 IP 会变”时不带 from=，写审计
func TestFromRestriction(t *testing.T) {
	t.Run("不是 IP", func(t *testing.T) {
		env := newProvisionEnv(t, provisionEnvOptions{originalAddr: "example.com"})
		id := env.add(nil)
		failed := env.waitFailed(id, fleet.StepLogin, fleet.CategoryNetwork)
		if !strings.Contains(failed.Error, "读不出主控在节点看到的地址") || env.called("apt-get") {
			t.Fatalf("login：%q", failed.Error)
		}
		if _, err := os.Lstat(env.authorizedKeysPath()); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("不应装上任何密钥")
		}
	})
	t.Run("IP 会变", func(t *testing.T) {
		env := newProvisionEnv(t, provisionEnvOptions{})
		id := env.add(func(body map[string]any) { body["controller_ip_changes"] = true })
		record, _ := env.waitReady(id)
		env.mu.Lock()
		installed := env.installedKey
		env.mu.Unlock()
		if strings.Contains(installed, "from=") || installed == "" || record.RestrictFrom || record.ControllerIP != "127.0.0.1" ||
			!env.hasAudit("node.from-unrestricted", id, "ok") {
			t.Fatalf("不限制来源：%q %+v", installed, record)
		}
	})
	t.Run("默认", func(t *testing.T) {
		env := newProvisionEnv(t, provisionEnvOptions{})
		record, _ := env.waitReady(env.add(nil))
		data, err := os.ReadFile(env.authorizedKeysPath())
		if err != nil || !strings.Contains(string(data), `,from="127.0.0.1" ssh-ed25519 `) || record.ControllerIP != "127.0.0.1" {
			t.Fatalf("默认带 from=：%q %+v", data, record)
		}
	})
}

// TestPlaintextAckRule 明文确认（D21，规格测试 15）：按浏览器的 Origin 判断，没有 Origin 时按这一跳（TLS 或回环来源）；不安全且没有
// 勾选时 400 cluster_plaintext_ack_required，否则往下走（探测结果不存在：409 cluster_probe_expired）。回环来源带 Origin http://example.com
// （宝塔的 nginx 在前面）也要勾选（M37）；要 root 的重试同样
func TestPlaintextAckRule(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	fingerprint := env.fingerprint()
	body := map[string]any{"probe_id": "p-0123456789abcdef", "fingerprint_confirmed": fingerprint, "expected_fingerprint": fingerprint,
		"user": "root", "password": "x"}
	withAck := func(ack bool) map[string]any {
		copied := cloneBody(body)
		copied["plaintext_ack"] = ack
		return copied
	}
	origin := func(remote, value string) func(*http.Request) {
		return func(request *http.Request) {
			request.RemoteAddr = remote
			if value != "" {
				request.Header.Set("Origin", value)
				parsed, _ := url.Parse(value)
				request.Host = parsed.Host
			}
		}
	}
	for _, test := range []struct {
		name, remote, origin string
		ack                  bool
		code                 string
	}{
		{"外部来源没有 Origin", "192.0.2.3:5", "", false, "cluster_plaintext_ack_required"},
		{"外部来源没有 Origin 勾选", "192.0.2.3:5", "", true, "cluster_probe_expired"},
		{"回环来源没有 Origin", "127.0.0.1:5", "", false, "cluster_probe_expired"},
		{"回环来源 http 的外部页面", "127.0.0.1:5", "http://example.com", false, "cluster_plaintext_ack_required"},
		{"回环来源 http 的外部页面勾选", "127.0.0.1:5", "http://example.com", true, "cluster_probe_expired"},
		{"https 页面", "127.0.0.1:5", "https://example.com", false, "cluster_probe_expired"},
		{"本机页面", "192.0.2.3:5", "http://127.0.0.1:8080", false, "cluster_probe_expired"},
		{"localhost 页面", "192.0.2.3:5", "http://localhost:8080", false, "cluster_probe_expired"},
	} {
		recorder := env.request(http.MethodPost, "/api/cluster/nodes", withAck(test.ack), origin(test.remote, test.origin))
		status := http.StatusConflict
		if test.code == "cluster_plaintext_ack_required" {
			status = http.StatusBadRequest
		}
		expectError(t, test.name, recorder, status, test.code)
	}

	// 要 root 的重试：登记一台在 root-setup 失败的节点
	id := "n-0a1b2c3d"
	record := cluster.NodeRecord{Name: "n1", Host: "127.0.0.1", SSHPort: env.sshPort(), LoginUser: "root", InstallDir: clusterDefaultInstallDir,
		KeyType: ssh.KeyAlgoED25519, Fingerprint: fingerprint, State: cluster.NodeRecordProvisionFailed, AddedAt: time.Now()}
	if err := env.controller.addNodeRecord(id, record); err != nil {
		t.Fatal(err)
	}
	progress := fleet.NewProgress()
	for index := range provisionStepIndex(fleet.StepRootSetup) {
		progress.Steps[index].State = fleet.StepDone
	}
	progress.Steps[provisionStepIndex(fleet.StepRootSetup)].State = fleet.StepFailed
	progress.Steps[provisionStepIndex(fleet.StepRootSetup)].Category = fleet.CategoryRootScript
	if err := env.f.writeProgress(id, progress); err != nil {
		t.Fatal(err)
	}
	expectError(t, "重试：外部页面", env.request(http.MethodPost, "/api/cluster/nodes/"+id+"/provision/retry",
		map[string]any{"password": "x"}, origin("127.0.0.1:5", "http://example.com")), http.StatusBadRequest, "cluster_plaintext_ack_required")
}

// cloneBody 复制一层 map
func cloneBody(source map[string]any) map[string]any {
	copied := make(map[string]any, len(source))
	for key, value := range source {
		copied[key] = value
	}
	return copied
}

// TestPreflightFailure 预检失败（规格测试 16）：sshd -T 的桩回答 allowtcpforwarding no → preflight 失败并写明原因，root 装机脚本
// 一次也没有跑
func TestPreflightFailure(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	env.controlFile("sshd-T.out", strings.Replace(provisionSSHD, "allowtcpforwarding yes", "allowtcpforwarding no", 1))
	id := env.add(nil)
	failed := env.waitFailed(id, fleet.StepPreflight, fleet.CategoryPreflight)
	if !strings.Contains(failed.Error, "sshd 不允许端口转发") {
		t.Fatalf("预检失败的原因：%q", failed.Error)
	}
	_, progress := env.waitDone(id)
	if env.called("apt-get") || env.called("useradd") || progress.Steps[provisionStepIndex(fleet.StepRootSetup)].State != fleet.StepPending {
		t.Fatal("预检失败时 root 装机脚本不应跑")
	}
	if lines := env.logs("集群主控：装机失败"); len(lines) != 1 || !strings.Contains(lines[0], "步骤=preflight") {
		t.Fatalf("L34：%q", lines)
	}
}

// TestNonRootSudoModes 非 root 用户经 sudo 装机（D56，规格测试 17）：免密 sudo 用 sudo -n bash -s、从不发密码行；要密码的 sudo 用
// D56 的包装；sudoers 只放行 bash 时同样免密、“密码行被 bash 执行”为 0；三种都装完，预检以 sudo 跑时 sshd -T 的桩照样收到
// addr=127.0.0.1（假 sudo 做了 env_reset，地址是登录时以登录用户读出的）；sudo 的密码不对 → login 失败（auth_failed）
func TestNonRootSudoModes(t *testing.T) {
	for _, test := range []struct {
		mode, command string
	}{
		{sshtest.SudoNoPasswd, "sudo -n bash -s"},
		{sshtest.SudoPassword, "sudo -k -S -p '' -- bash -c "},
		{sshtest.SudoNoPasswdBashOnly, "sudo -n bash -s"},
	} {
		t.Run(test.mode, func(t *testing.T) {
			env := newProvisionEnv(t, provisionEnvOptions{sudo: test.mode})
			env.waitReady(env.add(nil))
			if env.commandsWith(test.command) == 0 || env.server.Counters.PasswordLineExecuted.Load() != 0 {
				t.Fatalf("命令：%q", env.server.Commands())
			}
			args, _ := os.ReadFile(filepath.Join(env.records, "sshd-T.args"))
			if !strings.Contains(string(args), "user=aistudio,host=127.0.0.1,addr=127.0.0.1") {
				t.Fatalf("sshd -T 的参数：%q", args)
			}
		})
	}
	t.Run("sudo 密码不对", func(t *testing.T) {
		env := newProvisionEnv(t, provisionEnvOptions{sudo: sshtest.SudoPassword, sudoPassword: "other-" + randomHexForTest(t, 6)})
		failed := env.waitFailed(env.add(nil), fleet.StepLogin, fleet.CategoryAuthFailed)
		if !strings.Contains(failed.Error, "sudo") {
			t.Fatalf("login：%q", failed.Error)
		}
	})
}

// TestAuditFailureLoggedOnce 审计日志写不进去（D39）：操作照常进行，同一个错误只写一行 L48（不带绝对路径），不同的错误各写一行
func TestAuditFailureLoggedOnce(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	f := env.controller.fleet
	blocker := filepath.Join(env.dir, "blocker")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.audit.Path = filepath.Join(blocker, fleet.AuditFile)
	for range 3 {
		f.appendAudit(fleet.Entry{Action: "node.add", Node: "n-0a1b2c3d", Result: "ok"})
	}
	lines := logsWithPrefix(env.manager.requests, "集群：审计日志写入失败")
	if len(lines) != 1 {
		t.Fatalf("同一个错误应只写一行 L48：%q", lines)
	}
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	assertClusterLogPathless(t, lines[0], root)
	f.audit.Path = filepath.Join(env.dir, fleet.AuditFile)
	if err := os.Mkdir(f.audit.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	f.appendAudit(fleet.Entry{Action: "node.add", Node: "n-0a1b2c3d", Result: "ok"})
	if lines := logsWithPrefix(env.manager.requests, "集群：审计日志写入失败"); len(lines) != 2 {
		t.Fatalf("不同的错误各写一行 L48：%q", lines)
	}
}
