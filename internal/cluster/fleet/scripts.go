package fleet

import _ "embed"

// DispatcherScript 为分发器 cluster-ctl（bash，见 ctlscript/cluster-ctl.sh 与 spec 附录 A）：装机时由 root 脚本装到
// DispatcherPath（root 所有，0755），同目录另有 cluster-ctl.conf
//
//go:embed ctlscript/cluster-ctl.sh
var DispatcherScript []byte

// DispatcherPath 为分发器在节点上的路径（主控密钥的强制命令）
const DispatcherPath = "/usr/local/lib/aistudio2api/cluster-ctl"
