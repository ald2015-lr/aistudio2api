package sshtest

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 降权用的用户与组（nobody:nogroup）
const deprivilegedID = 65534

// RequireBash 在没有 bash（或 euid 为 0 且 deprivilege 为真时没有 setpriv）的机器上跳过测试
func RequireBash(t testing.TB, deprivilege bool) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("没有 bash，跳过")
	}
	if deprivilege && os.Geteuid() == 0 {
		if _, err := exec.LookPath("setpriv"); err != nil {
			t.Skip("以 root 运行且没有 setpriv（不能降权跑脚本），跳过")
		}
	}
}

// Bash 用 bash -s 跑 script（stdin），工作目录 dir、环境 env。euid 为 0 且 deprivilege 为真时先把 dir 整个交给 65534（上级目录在
// 系统临时目录下的补上其他人的 x 权限），再经 setpriv --reuid=65534 --regid=65534 --clear-groups --inh-caps=-all 降权执行：模拟
// root 工作的脚本在测试里从不以 root 运行（§0.4）。没有 bash 或 setpriv 时跳过测试
func Bash(t testing.TB, script []byte, env []string, dir string, deprivilege bool) (stdout, stderr []byte, exit int) {
	t.Helper()
	RequireBash(t, deprivilege)
	var out, errOut bytes.Buffer
	exit, err := runBash([]string{"-s"}, bytes.NewReader(script), &out, &errOut, env, dir, deprivilege && os.Geteuid() == 0)
	if err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), errOut.Bytes(), exit
}

// runBash 跑 bash args...；deprivilege 为真时把 dir 交给 65534 并经 setpriv 降权。命令跑完（不论退出码）时 err 为 nil
func runBash(args []string, stdin io.Reader, stdout, stderr io.Writer, env []string, dir string, deprivilege bool) (int, error) {
	name := "bash"
	argv := args
	if deprivilege {
		if err := handOver(dir); err != nil {
			return -1, err
		}
		name = "setpriv"
		argv = append([]string{"--reuid=65534", "--regid=65534", "--clear-groups", "--inh-caps=-all", "--", "bash"}, args...)
	}
	command := exec.Command(name, argv...)
	command.Dir = dir
	command.Env = env
	command.Stdin = stdin
	command.Stdout = stdout
	command.Stderr = stderr
	err := command.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// handOver 把 dir 整个交给 65534，dir 在系统临时目录下的各级上级目录补上其他人的 x 权限（测试的临时目录是 0700）
func handOver(dir string) error {
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(path, deprivilegedID, deprivilegedID)
	})
	if err != nil {
		return err
	}
	temp := filepath.Clean(os.TempDir())
	for parent := filepath.Dir(filepath.Clean(dir)); strings.HasPrefix(parent, temp+string(filepath.Separator)); parent = filepath.Dir(parent) {
		info, err := os.Stat(parent)
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o001 == 0 {
			if err := os.Chmod(parent, info.Mode().Perm()|0o001); err != nil {
				return err
			}
		}
	}
	return nil
}

// sudoEnv 为假 sudo 的 env_reset 之后的环境：SSH_CONNECTION 等一律不在
func sudoEnv(user string, sessionEnv []string, argv []string) []string {
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/" + "root", "USER=root", "LOGNAME=root", "SHELL=/bin/bash",
		"SUDO_USER=" + user, "SUDO_COMMAND=" + strings.Join(argv, " "),
	}
	for _, entry := range sessionEnv {
		if strings.HasPrefix(entry, "TERM=") {
			env = append(env, entry)
		}
	}
	return env
}

// loginEnv 为登录会话的环境：会话的环境加上 PATH、HOME、USER、LOGNAME、SHELL
func loginEnv(user string, sessionEnv []string) []string {
	home := "/home/" + user
	if user == "root" {
		home = "/" + "root"
	}
	env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + home, "USER=" + user, "LOGNAME=" + user, "SHELL=/bin/bash"}
	return append(env, sessionEnv...)
}

// defaultShell 为密码会话的默认外壳：读完 stdin（客户端发完会关闭 stdin），按命令的形状处理：
//   - bash <参数>：以登录用户跑（root 直接跑，非 root 也是本用户）；
//   - sudo [-n] [-k] [-S] [-p <提示>] [--] bash <参数>：按用户的 Sudo 模式（见包说明）。
//
// 其余命令回 127。bash 在 euid 为 0 时一律降权执行（见 Bash）
func (s *Server) defaultShell(session *Session, command string) int {
	user, _ := s.user(session.User)
	stdin, err := io.ReadAll(session.Stdin)
	if err != nil {
		fmt.Fprintln(session.Stderr, "sshtest: 读 stdin 失败")
		return 1
	}
	words, ok := splitWords(command)
	if !ok || len(words) == 0 {
		fmt.Fprintln(session.Stderr, "sshtest: 不支持的命令写法")
		return 127
	}
	switch words[0] {
	case "bash":
		return s.bash(session, user, words[1:], stdin, loginEnv(session.User, session.Env))
	case "sudo":
		return s.sudo(session, user, words[1:], stdin)
	}
	fmt.Fprintf(session.Stderr, "bash: %s: command not found\n", words[0])
	return 127
}

// sudo 模拟 sudo：选项只认 -n、-k、-S、-p <提示> 与 --，命令只认 bash
func (s *Server) sudo(session *Session, user User, words []string, stdin []byte) int {
	nonInteractive, fromStdin := false, false
	index := 0
options:
	for ; index < len(words); index++ {
		switch words[index] {
		case "-n":
			nonInteractive = true
		case "-k":
		case "-S":
			fromStdin = true
		case "-p":
			index++
		case "--":
			index++
			break options
		default:
			if strings.HasPrefix(words[index], "-") {
				fmt.Fprintf(session.Stderr, "sudo: invalid option -- '%s'\n", strings.TrimLeft(words[index], "-"))
				return 1
			}
			break options
		}
	}
	argv := words[min(index, len(words)):]
	if len(argv) == 0 {
		fmt.Fprintln(session.Stderr, "usage: sudo -h | -K | -k | -V")
		return 1
	}
	var needPassword bool
	switch user.Sudo {
	case SudoNoPasswd:
	case SudoPassword:
		needPassword = true
	case SudoNoPasswdBashOnly:
		needPassword = argv[0] != "bash"
	default:
		if nonInteractive {
			fmt.Fprintln(session.Stderr, "sudo: a password is required")
		} else {
			fmt.Fprintf(session.Stderr, "%s is not in the sudoers file.\n", session.User)
		}
		return 1
	}
	if needPassword {
		if nonInteractive {
			fmt.Fprintln(session.Stderr, "sudo: a password is required")
			return 1
		}
		if !fromStdin {
			fmt.Fprintln(session.Stderr, "sudo: a terminal is required to read the password; either use the -S option to read from standard input or configure an askpass helper")
			return 1
		}
		reader := bufio.NewReader(bytes.NewReader(stdin))
		accepted := false
		for attempt := 0; attempt < 3 && !accepted; attempt++ {
			line, err := reader.ReadString('\n')
			if err != nil && line == "" {
				fmt.Fprintln(session.Stderr, "sudo: no password was provided")
				return 1
			}
			if user.sudoPassword() != "" && strings.TrimSuffix(line, "\n") == user.sudoPassword() {
				accepted = true
				break
			}
			fmt.Fprintln(session.Stderr, "Sorry, try again.")
		}
		if !accepted {
			fmt.Fprintln(session.Stderr, "sudo: 3 incorrect password attempts")
			return 1
		}
		rest, _ := io.ReadAll(reader)
		stdin = rest
	}
	if argv[0] != "bash" {
		fmt.Fprintf(session.Stderr, "sudo: %s: command not found\n", argv[0])
		return 1
	}
	return s.bash(session, user, argv[1:], stdin, sudoEnv(session.User, session.Env, argv))
}

// bash 跑真实的 bash args...（euid 为 0 时降权）。bash -s 读到的第一行等于该用户的登录密码或 sudo 密码时记一次
// PasswordLineExecuted：密码行会被 bash 当成命令执行
func (s *Server) bash(session *Session, user User, args []string, stdin []byte, env []string) int {
	if len(args) > 0 && args[0] == "-s" && user.Password != "" {
		first, _, _ := bytes.Cut(stdin, []byte("\n"))
		if string(first) == user.Password || string(first) == user.sudoPassword() {
			s.Counters.PasswordLineExecuted.Add(1)
		}
	}
	deprivilege := os.Geteuid() == 0
	if deprivilege {
		if _, err := exec.LookPath("setpriv"); err != nil {
			fmt.Fprintln(session.Stderr, "sshtest: 以 root 运行且没有 setpriv，不跑 bash")
			return 127
		}
	}
	code, err := runBash(args, bytes.NewReader(stdin), session.Stdout, session.Stderr, env, s.shellDir, deprivilege)
	if err != nil {
		fmt.Fprintf(session.Stderr, "sshtest: 跑 bash 失败: %v\n", err)
		return 127
	}
	return code
}

// splitWords 按 shell 的规则拆分命令（只支持空白分隔、单引号与引号外的反斜杠转义；双引号与其他元字符一律不支持）
func splitWords(command string) ([]string, bool) {
	var words []string
	var current strings.Builder
	inWord, quoted := false, false
	for index := 0; index < len(command); index++ {
		character := command[index]
		switch {
		case quoted:
			if character == '\'' {
				quoted = false
				continue
			}
			current.WriteByte(character)
		case character == '\'':
			quoted, inWord = true, true
		case character == '\\':
			if index+1 >= len(command) {
				return nil, false
			}
			index++
			current.WriteByte(command[index])
			inWord = true
		case character == ' ' || character == '\t':
			if inWord {
				words = append(words, current.String())
				current.Reset()
				inWord = false
			}
		case strings.IndexByte("\"`$;&|<>(){}\n", character) >= 0:
			return nil, false
		default:
			current.WriteByte(character)
			inWord = true
		}
	}
	if quoted {
		return nil, false
	}
	if inWord {
		words = append(words, current.String())
	}
	return words, true
}
