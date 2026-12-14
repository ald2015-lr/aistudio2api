package fleet

import _ "embed"

// DispatcherScript 为分发器 cluster-ctl（bash，规格附录 A）：装机时由 root 脚本装到 DispatcherPath（root 所有，0755），
// 同目录另有 root 所有、0644 的 cluster-ctl.conf（安装目录、节点端口、主控 ID、节点用户、authorized_keys 的路径）。
// 它是主控密钥的强制命令：只认白名单里的命令与校验过的参数（与 ValidateArgs 同一套规则），从不执行别的命令
//
//go:embed ctlscript/cluster-ctl.sh
var DispatcherScript []byte

// rootSetupTemplateText 为 root 装机脚本的模板（规格附录 B），由 RenderRootSetup 渲染
//
//go:embed ctlscript/root-setup.sh.tmpl
var rootSetupTemplateText string

// preflightTemplateText 为预检脚本的模板（规格附录 C），由 RenderPreflight 渲染
//
//go:embed ctlscript/preflight.sh
var preflightTemplateText string

// parityScript 为主控本机的环境事实脚本（ParityScript）
//
//go:embed ctlscript/parity.sh
var parityScript []byte
