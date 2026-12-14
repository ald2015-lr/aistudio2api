// Package fleet 为多服务器的主控一侧（C3 起）：主控密钥（ed25519，只在 runtime/cluster/secrets/）、主机密钥的两步确认（只做密钥
// 交换的探测与严格的 known_hosts）、到节点的 SSH 连接（控制连接与 API 连接池、保活、疑似失联与重连、经 direct-tcpip 访问节点只
// 监听 127.0.0.1 的内部接口）与分发器 cluster-ctl（嵌入的 bash 脚本 ctlscript/cluster-ctl.sh，装到节点上作为主控密钥的强制命令；
// 命令与参数在主控与分发器两边按同一套规则校验，经控制连接执行，status 与 check-deps 的输出由 ParseCtlStatus、ParseCheckDeps
// 解析）；之后的提交在这里加装机脚本、预检、程序包、装机步骤与审计日志。
//
// 只在主控上用：节点一侧的代码路径从不导入这个包。只依赖 internal/cluster、golang.org/x/crypto/ssh（含 knownhosts）与标准库，
// 不依赖 app、api、config 与 aistudio（应用把配置换算成这里的参数）。从不写日志；错误里不带秘密（密码、令牌、私钥）、服务器上的
// 绝对路径（经 cluster.Pathless）与节点的地址（日志只按名称与 ID 称呼节点，D44）。主机密钥校验从不放宽：每一条连接（含装机时的
// 密码登录）都用严格的 known_hosts 回调，测试也没有绕过它的开关。测试用的进程内 SSH 服务器在 fleet/sshtest（只给测试导入）
package fleet
