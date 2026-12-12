# C3 commit 4 implementer notes (resume file)
Base: wip-c3 = d221aec (commit 3). Work in /home/user/wt-c3. Commit 4 on top.
Status log (append):
- started: reading spec §4 + App A
- openssh-server installed via apt (service masked), sshd at /usr/sbin/sshd
- created /run/sshd (0755) so TestRealSSHDIntegration runs as root
Design decisions (keep consistent):
- sshtest: Options plain (no atomic); Server.IgnoreKeepalive atomic.Bool + ResumeKeepalive(); KeepaliveOK option (default REQUEST_FAILURE like OpenSSH)
- sshtest.New (no listener, for bubbles) + Start (127.0.0.1:0); Commands()/Requests() methods
- default Shell = fake sudo (3 modes, env_reset) running real bash deprivileged via setpriv when euid 0
- Exec: no KILL on cancel for the 7 start-family verbs (D25/D27)
- ExecCapture returns (CaptureResult, error); ErrOutputTooLong; ErrorCategory()
- ErrKeyRefused on auth failure; maintainer stops only on ErrHostKeyChanged
- keepalive: tick-based single flight; failures counted at tick when outstanding
- dispatcher: unset locale vars? -> decided below; ERR trap -> 70; set -o errtrace after first line
