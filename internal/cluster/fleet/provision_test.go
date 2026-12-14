package fleet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// testClock 为测试的时钟：每次调用前进一秒
type testClock struct{ at time.Time }

func (c *testClock) now() time.Time {
	c.at = c.at.Add(time.Second)
	return c.at
}

// randomHexToken 返回运行时生成的 64 位十六进制令牌
func randomHexToken(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw)
}

// testSecret 返回内容为 text 的 SecretBytes（经 JSON 解码，与生产的来路一样）
func testSecret(t *testing.T, text string) *cluster.SecretBytes {
	t.Helper()
	quoted, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	var secret cluster.SecretBytes
	if err := json.Unmarshal(quoted, &secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(secret.Wipe)
	return &secret
}

// okSteps 返回每一步都直接完成的实现
func okSteps() map[string]StepFunc {
	steps := make(map[string]StepFunc)
	for _, info := range Steps() {
		steps[info.Name] = func(context.Context, *StepContext) error { return nil }
	}
	return steps
}

// readProgressFile 读 provision.json（测试里直接解码，不经 ReadProgress 的校验）
func readProgressFile(t *testing.T, path string) (Progress, string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var progress Progress
	if err := json.Unmarshal(data, &progress); err != nil {
		t.Fatal(err)
	}
	return progress, string(data)
}

func TestProgressPlan(t *testing.T) {
	want := []string{"probe", "login", "preflight", "root-setup", "verify-key", "bundle", "write-env", "write-node-json",
		"write-launch-env", "enable", "start", "check-deps", "read-admin-token", "connect", "proxy-check", "env-parity"}
	progress := NewProgress()
	if progress.Version != ProgressVersion || ProgressVersion != 1 || len(progress.Steps) != 16 {
		t.Fatalf("进度 %+v", progress)
	}
	for index, step := range progress.Steps {
		if step.Name != want[index] {
			t.Fatalf("第 %d 步 %q（应为 %q）", index+1, step.Name, want[index])
		}
		if wantRoot := index <= 4; step.NeedRoot != wantRoot {
			t.Fatalf("%s 的 need_root %v", step.Name, step.NeedRoot)
		}
		if step.State != StepPending || step.Category != "" || step.Error != "" || !step.Started.IsZero() {
			t.Fatalf("%s 不是全新的 pending：%+v", step.Name, step)
		}
	}
	plan := Steps()
	for index, info := range plan {
		if info.Name != want[index] || info.NeedRoot != (index <= 4) {
			t.Fatalf("Steps() 第 %d 项 %+v", index+1, info)
		}
	}
	// Steps() 每次给新的切片：改了不影响下一次
	plan[0].Name = "changed"
	if Steps()[0].Name != "probe" || NewProgress().Steps[0].Name != "probe" {
		t.Fatal("改 Steps() 的结果影响了步骤表")
	}
	// 全新的进度：JSON 里没有空的时间与输出
	data, err := json.Marshal(progress)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(data); strings.Contains(text, "started") || strings.Contains(text, "output") ||
		!strings.Contains(text, `"need_root":true`) || strings.Count(text, `"need_root"`) != 5 {
		t.Fatalf("JSON %s", text)
	}
}

func TestResumeFrom(t *testing.T) {
	index := func(name string) int { return slices.Index(want16(), name) }
	failAt := func(name string) Progress {
		progress := NewProgress()
		for i := range progress.Steps {
			if progress.Steps[i].Name == name {
				progress.Steps[i].State, progress.Steps[i].Category = StepFailed, CategoryInternal
				break
			}
			progress.Steps[i].State = StepDone
		}
		return progress
	}
	// 不要 root 的步骤失败：从那一步起
	for _, name := range []string{"bundle", "write-env", "start", "check-deps", "connect", "env-parity"} {
		progress := failAt(name)
		if got := progress.ResumeFrom(); got != index(name) {
			t.Fatalf("%s 失败：从第 %d 步起（应为 %d）", name, got, index(name))
		}
		if i, step, ok := progress.FirstFailed(); !ok || i != index(name) || step.Name != name {
			t.Fatalf("FirstFailed：%d %+v %v", i, step, ok)
		}
	}
	// 要 root 的步骤失败：从 login 起（root 的每一步都可以重跑）
	for _, name := range []string{"login", "preflight", "root-setup", "verify-key"} {
		if got := failAt(name).ResumeFrom(); got != index("login") {
			t.Fatalf("%s 失败：从第 %d 步起（应为 login %d）", name, got, index("login"))
		}
	}
	// login 之前的 probe 失败（例如从第 0 步起跑、还没开始就被取消）：从 probe 起，不然它一直停在失败
	if got := failAt("probe").ResumeFrom(); got != index("probe") {
		t.Fatalf("probe 失败：从第 %d 步起（应为 probe %d）", got, index("probe"))
	}
	// 没有失败：第一个没完成的步骤；都完成了为步骤数
	progress := NewProgress()
	for i := range 7 {
		progress.Steps[i].State = StepDone
	}
	progress.Steps[7].State = StepSkipped
	if got := progress.ResumeFrom(); got != 8 {
		t.Fatalf("没有失败：%d", got)
	}
	if _, _, ok := progress.FirstFailed(); ok {
		t.Fatal("没有失败的步骤")
	}
	for i := range progress.Steps {
		progress.Steps[i].State = StepDone
	}
	if got := progress.ResumeFrom(); got != 16 {
		t.Fatalf("都完成了：%d", got)
	}
}

// want16 返回 16 步的名字
func want16() []string {
	var names []string
	for _, info := range Steps() {
		names = append(names, info.Name)
	}
	return names
}

func TestMarkInterrupted(t *testing.T) {
	at := time.Unix(1_765_000_000, 0)
	progress := NewProgress()
	progress.Steps[0].State, progress.Steps[1].State = StepDone, StepDone
	progress.Steps[2].State, progress.Steps[2].Started = StepRunning, at
	before := progress.clone()
	if !progress.MarkInterrupted(at.Add(time.Minute)) {
		t.Fatal("有 running 的步骤应有改动")
	}
	step := progress.Steps[2]
	if step.State != StepFailed || step.Category != CategoryInterrupted || step.Error != InterruptedText || !step.NeedRoot ||
		!step.Finished.Equal(at.Add(time.Minute)) || !step.Started.Equal(at) {
		t.Fatalf("被中断的步骤 %+v", step)
	}
	if !progress.Updated.Equal(at.Add(time.Minute)) {
		t.Fatalf("Updated %v", progress.Updated)
	}
	for index, step := range progress.Steps {
		if index != 2 && !jsonEqual(t, step, before.Steps[index]) {
			t.Fatalf("第 %d 步不该变：%+v", index+1, step)
		}
	}
	// root 的步骤被中断：重试从 login 起；不要 root 的从那一步起
	if got := progress.ResumeFrom(); got != 1 {
		t.Fatalf("ResumeFrom %d", got)
	}
	// 没有 running 的步骤：没有改动
	again := progress.clone()
	if progress.MarkInterrupted(at.Add(time.Hour)) || !jsonEqual(t, progress, again) {
		t.Fatal("没有 running 的步骤时不应有改动")
	}
	other := NewProgress()
	other.Steps[10].State = StepRunning
	if !other.MarkInterrupted(at) || other.ResumeFrom() != 10 || other.Steps[10].NeedRoot {
		t.Fatalf("start 被中断：%+v", other.Steps[10])
	}
	// 主控在两次写 provision.json 之间退出（前 6 步 done、其余 pending，没有 running 也没有 failed）：第一个没完成的步骤记为
	// 被中断，重试从那一步起
	between := NewProgress()
	for index := range 6 {
		between.Steps[index].State = StepDone
	}
	if !between.MarkInterrupted(at) {
		t.Fatal("两次存盘之间退出：应有改动")
	}
	if step := between.Steps[6]; step.State != StepFailed || step.Category != CategoryInterrupted || step.Error != InterruptedText ||
		step.Name != StepWriteEnv || !step.Started.Equal(at) || !step.Finished.Equal(at) || !between.Updated.Equal(at) {
		t.Fatalf("两次存盘之间退出：%+v", step)
	}
	if index, _, ok := between.FirstFailed(); !ok || index != 6 || between.ResumeFrom() != 6 {
		t.Fatalf("两次存盘之间退出：FirstFailed %d %v，ResumeFrom %d", index, ok, between.ResumeFrom())
	}
	for _, step := range between.Steps[7:] {
		if step.State != StepPending {
			t.Fatalf("%s 不该变：%+v", step.Name, step)
		}
	}
	// 添加时写出进度之后、装机还没开始（全部 pending）：probe 记为被中断，重试从 probe 起
	fresh := NewProgress()
	if !fresh.MarkInterrupted(at) || fresh.Steps[0].State != StepFailed || !fresh.Steps[0].NeedRoot || fresh.ResumeFrom() != 0 {
		t.Fatalf("装机还没开始：%+v，ResumeFrom %d", fresh.Steps[0], fresh.ResumeFrom())
	}
	// 都完成了（含 skipped）：不改
	complete := NewProgress()
	for index := range complete.Steps {
		complete.Steps[index].State = StepDone
	}
	complete.Steps[11].State, complete.Steps[11].Note = StepSkipped, "WAA_BACKEND=go"
	unchanged := complete.clone()
	if complete.MarkInterrupted(at) || !jsonEqual(t, complete, unchanged) {
		t.Fatal("都完成了：不应有改动")
	}
	// 已有失败的步骤：不改（之后的 pending 是失败时没跑到的）
	failedBefore := NewProgress()
	for index := range 5 {
		failedBefore.Steps[index].State = StepDone
	}
	failedBefore.Steps[5].State, failedBefore.Steps[5].Category = StepFailed, CategoryBundle
	unchanged = failedBefore.clone()
	if failedBefore.MarkInterrupted(at) || !jsonEqual(t, failedBefore, unchanged) {
		t.Fatal("已有失败的步骤：不应有改动")
	}

	// 写进文件再读回来：ReadProgress 校验格式；不存在时 exists 为假
	dir := t.TempDir()
	path := filepath.Join(dir, "provision.json")
	if _, exists, err := ReadProgress(path); exists || err != nil {
		t.Fatalf("不存在：%v %v", exists, err)
	}
	data, err := json.Marshal(progress)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	read, exists, err := ReadProgress(path)
	if err != nil || !exists || !jsonEqual(t, read, progress) {
		t.Fatalf("读回来：%v %v", exists, err)
	}
	bad := map[string]func(*Progress){
		"版本":   func(p *Progress) { p.Version = 2 },
		"步数":   func(p *Progress) { p.Steps = p.Steps[:15] },
		"名字":   func(p *Progress) { p.Steps[3].Name = "other" },
		"状态":   func(p *Progress) { p.Steps[3].State = "weird" },
		"类别":   func(p *Progress) { p.Steps[3].Category = "weird" },
		"root": func(p *Progress) { p.Steps[3].NeedRoot = false },
	}
	for name, change := range bad {
		broken := progress.clone()
		change(&broken)
		data, err := json.Marshal(broken)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, exists, err := ReadProgress(path); err == nil || !exists || strings.Contains(err.Error(), dir) {
			t.Fatalf("%s 不对：%v %v", name, exists, err)
		}
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, exists, err := ReadProgress(path); err == nil || !exists || strings.Contains(err.Error(), dir) {
		t.Fatalf("坏的 JSON：%v %v", exists, err)
	}
}

// jsonEqual 按 JSON 比较两个值
func jsonEqual(t *testing.T, left, right any) bool {
	t.Helper()
	a, err := json.Marshal(left)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(right)
	if err != nil {
		t.Fatal(err)
	}
	return string(a) == string(b)
}

func TestRunnerRedacts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runtime", "cluster", "nodes", "n-0a1b2c3d", "provision.json")
	password := "sentinel PW;$(x)'\"\\é<&>%-" + randomHexToken(t)[:8]
	token := randomHexToken(t)
	redactor := &cluster.Redactor{}
	redactor.AddSecret(testSecret(t, password))
	redactor.AddText(token)
	// 后登记的秘密：写进输出之后才登记。约定是先登记再写（见 StepContext.Output）；Runner 存之前的第二次打码只是兜底，换得掉
	// 整段落在截断之后的行里的
	late := randomHexToken(t)[:40]
	absolute := filepath.Join(dir, "runtime", "cluster", "bundles", "x.tar.gz")
	clock := &testClock{at: time.Unix(1_765_000_000, 0)}
	steps := okSteps()
	steps[StepBundle] = func(_ context.Context, sc *StepContext) error {
		fmt.Fprintf(sc.Output, "密码=%s\n令牌 %s\n文件 %s\n", password, token, absolute)
		// 秘密分在两次写里
		half := len(token) / 2
		sc.Output.Write([]byte("分开写 " + token[:half]))
		sc.Output.Write([]byte(token[half:] + " 结束\n"))
		// 秘密跨过第 1000 个字符：Runner 要把打码器交给 OutputBuffer，先整行打码再截断（只在截断之后打码会留下秘密的前半截）
		fmt.Fprintf(sc.Output, "%s%s\n", strings.Repeat("x", 990), password)
		fmt.Fprintf(sc.Output, "%s%s\n", strings.Repeat("x", 990), token)
		// 标准错误的写入端：整行写完时 late 还没登记，LineWriter 交出的是原文，靠 Runner 存之前的第二次打码换掉（这一行短）
		stderr := sc.Output.NewStream()
		fmt.Fprintf(stderr, "stderr 里的 %s\n", late)
		redactor.AddText(late)
		sc.Warn("警告里的 " + token + " 与 " + absolute)
		sc.Note("说明里的 " + password)
		return &StepError{Category: CategoryBundle, Text: "装不上：" + password + " | " + token + "\n" + absolute}
	}
	runner := &Runner{Path: path, Redactor: redactor, Now: clock.now, Steps: steps, Roots: []string{dir}}
	progress := NewProgress()
	err := runner.Run(context.Background(), &progress, 1)
	var failure *StepError
	if !errors.As(err, &failure) || failure.Category != CategoryBundle {
		t.Fatalf("应在 bundle 失败：%v", err)
	}
	_, text := readProgressFile(t, path)
	secrets := map[string]string{"密码": password, "令牌": token, "后登记的令牌": late, "绝对路径": dir,
		"密码的前 10 个字符": password[:10], "令牌的前 10 个字符": token[:10]}
	check := func(where, text string) {
		t.Helper()
		for name, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Fatalf("%s 里有%s：%s", where, name, text)
			}
		}
	}
	check("provision.json", text)
	check("返回的错误", err.Error())
	if !strings.Contains(text, cluster.RedactedMark) {
		t.Fatalf("provision.json 里没有 %s：%s", cluster.RedactedMark, text)
	}
	saved, _ := readProgressFile(t, path)
	step := saved.Steps[slices.Index(want16(), StepBundle)]
	if step.State != StepFailed || step.Category != CategoryBundle || strings.ContainsAny(step.Error, "|\n") ||
		!strings.HasPrefix(step.Error, "装不上："+cluster.RedactedMark) || step.Error != failure.Text {
		t.Fatalf("失败的步骤 %+v（返回 %+v）", step, failure)
	}
	wantOutput := []string{"密码=" + cluster.RedactedMark, "令牌 " + cluster.RedactedMark,
		"文件 " + filepath.Base(dir) + "/runtime/cluster/bundles/x.tar.gz", "分开写 " + cluster.RedactedMark + " 结束"}
	wantOutput = append(wantOutput, strings.Repeat("x", 990)+cluster.RedactedMark, strings.Repeat("x", 990)+cluster.RedactedMark,
		"stderr 里的 "+cluster.RedactedMark)
	if !slices.Equal(step.Output, wantOutput) {
		t.Fatalf("输出 %q", step.Output)
	}
	if len(step.Warnings) != 1 || step.Note != "说明里的 "+cluster.RedactedMark {
		t.Fatalf("警告 %q、说明 %q", step.Warnings, step.Note)
	}
	// 之后的步骤没有跑
	for _, later := range saved.Steps[slices.Index(want16(), StepBundle)+1:] {
		if later.State != StepPending {
			t.Fatalf("%s 不该跑：%+v", later.Name, later)
		}
	}
	// 不是 StepError 的错误：按 ErrorCategory 归类（归不了的为 internal），带路径的错误去掉绝对路径
	steps[StepBundle] = func(context.Context, *StepContext) error {
		_, err := os.ReadFile(absolute)
		return err
	}
	progress = NewProgress()
	err = runner.Run(context.Background(), &progress, 5)
	if !errors.As(err, &failure) || failure.Category != CategoryInternal || strings.Contains(failure.Text, dir) ||
		!strings.Contains(failure.Text, "bundles/x.tar.gz") {
		t.Fatalf("读文件失败：%+v", failure)
	}
	// 包在别的错误里的 StepError：类别照旧，原因为全文；原因为空时写明哪一步失败
	steps[StepBundle] = func(context.Context, *StepContext) error {
		return fmt.Errorf("上传程序包: %w", &StepError{Category: CategoryNetwork, Text: "连接断了"})
	}
	progress = NewProgress()
	if err := runner.Run(context.Background(), &progress, 5); !errors.As(err, &failure) || failure.Category != CategoryNetwork ||
		failure.Text != "上传程序包: 连接断了" {
		t.Fatalf("包起来的 StepError：%+v", failure)
	}
	steps[StepBundle] = func(context.Context, *StepContext) error { return &StepError{Category: "weird"} }
	progress = NewProgress()
	if err := runner.Run(context.Background(), &progress, 5); !errors.As(err, &failure) || failure.Category != CategoryInternal ||
		failure.Text != "装机步骤 bundle 失败" {
		t.Fatalf("没有原因、类别不认识：%+v", failure)
	}
	steps[StepBundle] = func(context.Context, *StepContext) error { return fmt.Errorf("连接节点: %w", ErrHostKeyChanged) }
	progress = NewProgress()
	if err := runner.Run(context.Background(), &progress, 5); !errors.As(err, &failure) || failure.Category != CategoryHostKeyChanged {
		t.Fatalf("主机密钥变了：%v", err)
	}
	// 跳过的步骤：skipped，说明打码
	steps[StepBundle] = func(context.Context, *StepContext) error { return SkipStep("跳过 " + token) }
	progress = NewProgress()
	if err := runner.Run(context.Background(), &progress, 5); err != nil {
		t.Fatalf("跳过一步：%v", err)
	}
	saved, text = readProgressFile(t, path)
	check("跳过之后的 provision.json", text)
	if step := saved.Steps[5]; step.State != StepSkipped || step.Note != "跳过 "+cluster.RedactedMark {
		t.Fatalf("跳过的步骤 %+v", step)
	}
	for _, step := range saved.Steps[5:] {
		if step.State != StepDone && step.State != StepSkipped {
			t.Fatalf("%s：%+v", step.Name, step)
		}
	}
	// 没有打码器（Redactor 为 nil）：仍按模式打码（单独的 64 位十六进制等），令牌不原样落盘
	bare := &Runner{Path: path, Now: clock.now, Steps: okSteps()}
	bare.Steps[StepBundle] = func(_ context.Context, sc *StepContext) error {
		fmt.Fprintf(sc.Output, "令牌 %s\n", token)
		sc.Warn("警告里的 " + token)
		return &StepError{Category: CategoryBundle, Text: "装不上：" + token}
	}
	progress = NewProgress()
	if err := bare.Run(context.Background(), &progress, 5); !errors.As(err, &failure) || strings.Contains(failure.Text, token) {
		t.Fatalf("没有打码器：%v", err)
	}
	saved, text = readProgressFile(t, path)
	if strings.Contains(text, token) || !slices.Equal(saved.Steps[5].Output, []string{"令牌 " + cluster.RedactedMark}) {
		t.Fatalf("没有打码器时 provision.json 里有令牌：%s", text)
	}
}

func TestOutputRing(t *testing.T) {
	buffer := NewOutputBuffer(nil)
	for index := range 250 {
		fmt.Fprintf(buffer, "第 %d 行\n", index+1)
	}
	lines := buffer.Lines()
	if len(lines) != MaxOutputLines || lines[0] != "第 51 行" || lines[199] != "第 250 行" {
		t.Fatalf("%d 行：%q … %q", len(lines), lines[0], lines[len(lines)-1])
	}
	for index, line := range lines {
		if line != fmt.Sprintf("第 %d 行", index+51) {
			t.Fatalf("第 %d 项 %q", index, line)
		}
	}
	// 1500 个字符的一行截到 1000 个字符（按字符计，不截断多字节字符）
	long := NewOutputBuffer(nil)
	long.Write([]byte(strings.Repeat("长", 1500) + "\n"))
	long.Write([]byte("没有换行的半行"))
	long.Close()
	lines = long.Lines()
	if len(lines) != 2 || utf8.RuneCountInString(lines[0]) != 1000 || lines[0] != strings.Repeat("长", 1000) || lines[1] != "没有换行的半行" {
		t.Fatalf("长行：%d 行，第一行 %d 个字符", len(lines), utf8.RuneCountInString(lines[0]))
	}
	// 先整行打码再截断：秘密跨过第 1000 个字符也不漏出半截
	token := randomHexToken(t)
	redactor := &cluster.Redactor{}
	redactor.AddText(token)
	cut := NewOutputBuffer(redactor)
	cut.Write([]byte(strings.Repeat("x", 980) + token[:30]))
	cut.Write([]byte(token[30:] + "\n"))
	lines = cut.Lines()
	if len(lines) != 1 || strings.Contains(lines[0], token[:20]) || !strings.HasPrefix(lines[0], strings.Repeat("x", 980)+"[已") {
		t.Fatalf("跨截断位置的秘密：%q", lines)
	}
	// 没有打码器（nil）：仍按模式打码
	patterns := NewOutputBuffer(nil)
	fmt.Fprintf(patterns, "令牌 %s\n", token)
	if lines := patterns.Lines(); !slices.Equal(lines, []string{"令牌 " + cluster.RedactedMark}) {
		t.Fatalf("没有打码器：%q", lines)
	}
	// 两个写入端各自拼行，不把两路的半行拼在一起
	streams := NewOutputBuffer(nil)
	other := streams.NewStream()
	streams.Write([]byte("标准输出的前半"))
	other.Write([]byte("标准错误一整行\n"))
	streams.Write([]byte("与后半\n"))
	if lines := streams.Lines(); !slices.Equal(lines, []string{"标准错误一整行", "标准输出的前半与后半"}) {
		t.Fatalf("两路输出：%q", lines)
	}
}

func TestRunnerSavesEachTransition(t *testing.T) {
	dir := t.TempDir()
	nodeDir := filepath.Join(dir, "nodes", "n-0a1b2c3d")
	path := filepath.Join(nodeDir, "provision.json")
	clock := &testClock{at: time.Unix(1_765_000_000, 0)}
	var changes []Progress
	steps := okSteps()
	steps[StepPreflight] = func(_ context.Context, sc *StepContext) error {
		sc.Warn("节点没有开启时间同步（NTP），时钟偏差会被告警")
		return nil
	}
	steps[StepCheckDeps] = func(_ context.Context, sc *StepContext) error {
		sc.Note("WAA_BACKEND=go，不用检查浏览器依赖")
		return SkipStep("WAA_BACKEND=go，不用检查浏览器依赖")
	}
	runner := &Runner{Path: path, Now: clock.now, Steps: steps}
	var previous os.FileInfo
	runner.OnChange = func(progress Progress) {
		// 每次通知之前文件已经写好：文件内容与交出的进度相同
		saved, _ := readProgressFile(t, path)
		if !jsonEqual(t, saved, progress) {
			t.Fatalf("第 %d 次通知时文件与进度不同", len(changes)+1)
		}
		// 原子写（临时文件换名替换）：临时文件是在旧文件还在时建的，每次保存之后都是另一个文件；原地改写时还是同一个
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if previous != nil && os.SameFile(previous, info) {
			t.Fatalf("第 %d 次保存是原地改写 provision.json（不是换名替换）", len(changes)+1)
		}
		previous = info
		changes = append(changes, progress)
	}
	progress := NewProgress()
	progress.Steps[0].State = StepDone
	if err := runner.Run(context.Background(), &progress, 1); err != nil {
		t.Fatal(err)
	}
	// 开始时 1 次，15 步各开始与结束 2 次，一条警告与一条说明各 1 次
	if want := 1 + 2*15 + 2; len(changes) != want {
		t.Fatalf("通知 %d 次（应为 %d）", len(changes), want)
	}
	// 交出的是深拷贝：之后的改动不影响已经交出的
	if changes[0].Steps[1].State != StepPending || changes[1].Steps[1].State != StepRunning || changes[2].Steps[1].State != StepDone {
		t.Fatalf("前三次通知：%s %s %s", changes[0].Steps[1].State, changes[1].Steps[1].State, changes[2].Steps[1].State)
	}
	last := changes[len(changes)-1]
	for _, step := range last.Steps {
		if (step.Name == StepCheckDeps && step.State != StepSkipped) || (step.Name != StepCheckDeps && step.State != StepDone) {
			t.Fatalf("%s：%+v", step.Name, step)
		}
		if step.Name != StepProbe && (step.Started.IsZero() || step.Finished.Before(step.Started)) {
			t.Fatalf("%s 的时间：%+v", step.Name, step)
		}
	}
	if preflight := last.Steps[2]; len(preflight.Warnings) != 1 {
		t.Fatalf("预检的警告：%+v", preflight)
	}
	if !jsonEqual(t, last, progress) {
		t.Fatal("最后一次通知与进度不同")
	}
	read, exists, err := ReadProgress(path)
	if err != nil || !exists || !jsonEqual(t, read, progress) {
		t.Fatalf("ReadProgress：%v %v", exists, err)
	}
	// 文件 0600、目录 0700；目录里只有 provision.json（没有留下临时文件；原子写由 OnChange 里的比较检查）
	if runtime.GOOS != "windows" {
		if mode := fileMode(t, path); mode != 0o600 {
			t.Fatalf("provision.json 的权限 %o", mode)
		}
		if mode := fileMode(t, nodeDir); mode != 0o700 {
			t.Fatalf("节点目录的权限 %o", mode)
		}
	}
	entries, err := os.ReadDir(nodeDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "provision.json" {
		t.Fatalf("节点目录 %v", entries)
	}
	// 从失败的 bundle 重跑（D18）：失败的那一步先重置（旧的输出、时间与原因清掉），之前的不动，之后的本来就是 pending
	beforeLogin := progress.Steps[1]
	progress.Steps[5] = Step{Name: StepBundle, State: StepFailed, Category: CategoryBundle, Error: "上次的失败", Started: clock.now(),
		Finished: clock.now(), Output: []string{"上次的输出"}}
	for index := 6; index < len(progress.Steps); index++ {
		progress.Steps[index] = Step{Name: progress.Steps[index].Name, State: StepPending}
	}
	if from := progress.ResumeFrom(); from != 5 {
		t.Fatalf("ResumeFrom %d", from)
	}
	changes = nil
	steps[StepBundle] = func(context.Context, *StepContext) error {
		return &StepError{Category: CategoryBundle, Text: "生成失败"}
	}
	if err := runner.Run(context.Background(), &progress, 5); err == nil {
		t.Fatal("应失败")
	}
	if first := changes[0]; !jsonEqual(t, first.Steps[5], Step{Name: StepBundle, State: StepPending}) ||
		first.Steps[15].State != StepPending || !jsonEqual(t, first.Steps[1], beforeLogin) {
		t.Fatalf("重跑前的重置：%+v", first.Steps)
	}
	if len(changes) != 3 {
		t.Fatalf("重跑失败的通知 %d 次", len(changes))
	}
	// 没有实现的步骤：internal 失败；from 越界与格式不对的进度：报错、不写文件
	delete(steps, StepEnable)
	steps[StepBundle] = func(context.Context, *StepContext) error { return nil }
	var failure *StepError
	if err := runner.Run(context.Background(), &progress, 5); !errors.As(err, &failure) || failure.Category != CategoryInternal ||
		progress.Steps[9].State != StepFailed {
		t.Fatalf("没有实现的步骤：%v %+v", err, progress.Steps[9])
	}
	changes = nil
	if err := runner.Run(context.Background(), &progress, 17); err == nil || len(changes) != 0 {
		t.Fatalf("from 越界：%v", err)
	}
	broken := NewProgress()
	broken.Steps = broken.Steps[:3]
	if err := runner.Run(context.Background(), &broken, 0); err == nil || len(changes) != 0 {
		t.Fatalf("格式不对的进度：%v", err)
	}
}

func TestRunnerCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodes", "n-0a1b2c3d", "provision.json")
	clock := &testClock{at: time.Unix(1_765_000_000, 0)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	steps := okSteps()
	steps[StepStart] = func(ctx context.Context, sc *StepContext) error {
		close(started)
		<-ctx.Done()
		return fmt.Errorf("等节点起来: %w", ctx.Err())
	}
	runner := &Runner{Path: path, Now: clock.now, Steps: steps}
	progress := NewProgress()
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx, &progress, 1) }()
	<-started
	cancel()
	err := <-done
	var failure *StepError
	if !errors.As(err, &failure) || failure.Category != CategoryInterrupted || failure.Text != InterruptedText {
		t.Fatalf("取消：%v", err)
	}
	saved, _ := readProgressFile(t, path)
	startIndex := slices.Index(want16(), StepStart)
	for index, step := range saved.Steps {
		switch {
		case index == startIndex:
			if step.State != StepFailed || step.Category != CategoryInterrupted || step.Error != InterruptedText || step.NeedRoot {
				t.Fatalf("被取消的步骤 %+v", step)
			}
		case index > startIndex:
			if step.State != StepPending {
				t.Fatalf("%s 不该跑：%+v", step.Name, step)
			}
		case index > 0:
			if step.State != StepDone {
				t.Fatalf("%s：%+v", step.Name, step)
			}
		}
	}
	if got := saved.ResumeFrom(); got != startIndex {
		t.Fatalf("重试从第 %d 步起（应为 start %d）", got, startIndex)
	}

	// 一步完成之后、下一步开始之前取消：下一步记为被中断（不让进度停在没有失败步骤的样子）
	ctx, cancel = context.WithCancel(context.Background())
	steps[StepStart] = func(context.Context, *StepContext) error { return nil }
	steps[StepLogin] = func(context.Context, *StepContext) error {
		cancel()
		return nil
	}
	progress = NewProgress()
	if err := runner.Run(ctx, &progress, 1); !errors.As(err, &failure) || failure.Category != CategoryInterrupted {
		t.Fatalf("两步之间取消：%v", err)
	}
	if progress.Steps[1].State != StepDone || progress.Steps[2].State != StepFailed || progress.Steps[2].Category != CategoryInterrupted ||
		progress.Steps[3].State != StepPending {
		t.Fatalf("两步之间取消：%+v", progress.Steps[:4])
	}
	if got := progress.ResumeFrom(); got != 1 {
		t.Fatalf("root 的步骤被中断：从第 %d 步起", got)
	}

	// 从 probe 起跑、还没开始就取消：probe 记为被中断，重试从 probe 起；重跑成功之后没有失败的步骤
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	steps[StepLogin] = func(context.Context, *StepContext) error { return nil }
	progress = NewProgress()
	if err := runner.Run(cancelled, &progress, 0); !errors.As(err, &failure) || failure.Category != CategoryInterrupted {
		t.Fatalf("从 probe 起跑就取消：%v", err)
	}
	if index, _, ok := progress.FirstFailed(); !ok || index != 0 || progress.ResumeFrom() != 0 {
		t.Fatalf("probe 被中断：FirstFailed %d %v，ResumeFrom %d", index, ok, progress.ResumeFrom())
	}
	if err := runner.Run(context.Background(), &progress, progress.ResumeFrom()); err != nil {
		t.Fatal(err)
	}
	if index, step, ok := progress.FirstFailed(); ok {
		t.Fatalf("重跑成功之后仍有失败的步骤：%d %+v", index, step)
	}
}

func TestRunnerKeepsDoneSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodes", "n-0a1b2c3d", "provision.json")
	clock := &testClock{at: time.Unix(1_765_000_000, 0)}
	// ran 为这一轮跑了哪些步骤（每轮清空），runs 为各步一共跑过几次（写进输出）
	ran, runs := make(map[string]int), make(map[string]int)
	rootScriptFails := false
	steps := make(map[string]StepFunc)
	for _, info := range Steps() {
		name := info.Name
		steps[name] = func(_ context.Context, sc *StepContext) error {
			ran[name]++
			runs[name]++
			fmt.Fprintf(sc.Output, "第 %d 次跑 %s\n", runs[name], name)
			switch {
			case name == StepCheckDeps:
				return SkipStep("WAA_BACKEND=go，不用检查浏览器依赖")
			case name == StepEnvParity:
				sc.Warn("字体包与主控不同")
			case name == StepRootSetup && rootScriptFails:
				return &StepError{Category: CategoryRootScript, Text: "root 脚本失败"}
			}
			return nil
		}
	}
	runner := &Runner{Path: path, Now: clock.now, Steps: steps}
	progress := NewProgress()
	progress.Steps[0].State = StepDone
	if err := runner.Run(context.Background(), &progress, stepIndex(StepLogin)); err != nil {
		t.Fatal(err)
	}
	// D63 的重新授权：就绪的节点把 connect 设为 pending，从 login 起跑 → 只重跑 root 的 4 步与 connect；别的步骤（check-deps 的
	// skipped 与说明、env-parity 的警告、各步的输出与时间）原样保留
	connect := stepIndex(StepConnect)
	reauthorize := func() Progress {
		t.Helper()
		progress.Steps[connect] = Step{Name: StepConnect, State: StepPending}
		before := progress.clone()
		clear(ran)
		return before
	}
	rerun := map[string]int{StepLogin: 1, StepPreflight: 1, StepRootSetup: 1, StepVerifyKey: 1, StepConnect: 1}
	before := reauthorize()
	if err := runner.Run(context.Background(), &progress, stepIndex(StepLogin)); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(ran, rerun) {
		t.Fatalf("重新授权跑了 %v（应为 %v）", ran, rerun)
	}
	saved, _ := readProgressFile(t, path)
	for index, step := range progress.Steps {
		if rerun[step.Name] == 0 {
			if !jsonEqual(t, step, before.Steps[index]) {
				t.Fatalf("%s 不该动：%+v（之前 %+v）", step.Name, step, before.Steps[index])
			}
			continue
		}
		if step.State != StepDone || !slices.Equal(step.Output, []string{"第 2 次跑 " + step.Name}) {
			t.Fatalf("%s 应重跑：%+v", step.Name, step)
		}
	}
	if !jsonEqual(t, saved, progress) {
		t.Fatal("provision.json 与进度不同")
	}
	if deps := progress.Steps[stepIndex(StepCheckDeps)]; deps.State != StepSkipped || deps.Note != "WAA_BACKEND=go，不用检查浏览器依赖" {
		t.Fatalf("check-deps：%+v", deps)
	}
	if parity := progress.Steps[stepIndex(StepEnvParity)]; len(parity.Warnings) != 1 {
		t.Fatalf("env-parity 的警告：%+v", parity)
	}

	// 重新授权时 root-setup 失败，之后输入密码重试（D18：从 login 起）：root 的 4 步重跑，之后只跑没完成的 connect
	before = reauthorize()
	rootScriptFails = true
	var failure *StepError
	if err := runner.Run(context.Background(), &progress, stepIndex(StepLogin)); !errors.As(err, &failure) ||
		failure.Category != CategoryRootScript {
		t.Fatalf("root-setup 失败：%v", err)
	}
	if from := progress.ResumeFrom(); from != stepIndex(StepLogin) || progress.Steps[connect].State != StepPending ||
		!jsonEqual(t, progress.Steps[stepIndex(StepBundle)], before.Steps[stepIndex(StepBundle)]) {
		t.Fatalf("root-setup 失败之后：ResumeFrom %d，%+v", from, progress.Steps)
	}
	rootScriptFails = false
	clear(ran)
	if err := runner.Run(context.Background(), &progress, progress.ResumeFrom()); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(ran, rerun) {
		t.Fatalf("重试跑了 %v（应为 %v）", ran, rerun)
	}
	if _, _, ok := progress.FirstFailed(); ok || progress.ResumeFrom() != len(progress.Steps) {
		t.Fatalf("重试之后：%+v", progress.Steps)
	}
}

func TestRunnerSaveFailure(t *testing.T) {
	dir := t.TempDir()
	nodeDir := filepath.Join(dir, "nodes", "n-0a1b2c3d")
	path := filepath.Join(nodeDir, "provision.json")
	clock := &testClock{at: time.Unix(1_765_000_000, 0)}
	// 把节点目录换成同名的普通文件：之后写 provision.json 一定失败（以 root 运行也一样）
	breakDir := func() {
		t.Helper()
		if err := os.RemoveAll(nodeDir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(nodeDir, []byte("不是目录"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	restoreDir := func() {
		t.Helper()
		if err := os.Remove(nodeDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(nodeDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	steps := okSteps()
	runner := &Runner{Path: path, Now: clock.now, Steps: steps, Roots: []string{dir}}
	fresh := func() Progress {
		progress := NewProgress()
		progress.Steps[0].State = StepDone
		return progress
	}
	// 写不成时：返回 *StepError（internal，原因不带绝对路径），内存里那一步记为失败，FirstFailed 与 ResumeFrom 看得到
	expectFailed := func(name string, err error, progress Progress, index int) {
		t.Helper()
		var failure *StepError
		if !errors.As(err, &failure) || failure.Category != CategoryInternal || strings.Contains(failure.Text, dir) ||
			!strings.Contains(failure.Text, "装机进度") {
			t.Fatalf("%s：%v", name, err)
		}
		at, step, ok := progress.FirstFailed()
		if !ok || at != index || step.Category != CategoryInternal || step.Error != failure.Text || step.Finished.IsZero() {
			t.Fatalf("%s：FirstFailed %d %+v %v", name, at, step, ok)
		}
		for _, later := range progress.Steps[index+1:] {
			if later.State != StepPending {
				t.Fatalf("%s：%s 不该跑：%+v", name, later.Name, later)
			}
		}
	}

	// 一步结束时写不成
	steps[StepBundle] = func(context.Context, *StepContext) error {
		breakDir()
		return nil
	}
	progress := fresh()
	err := runner.Run(context.Background(), &progress, 1)
	expectFailed("bundle 结束时写不成", err, progress, stepIndex(StepBundle))
	if progress.ResumeFrom() != stepIndex(StepBundle) {
		t.Fatalf("ResumeFrom %d", progress.ResumeFrom())
	}

	// 一步开始时（记 running 的那一次）写不成：login 记为 done 之后把目录换掉，preflight 记为失败；重试从 login 起
	restoreDir()
	steps[StepBundle] = func(context.Context, *StepContext) error { return nil }
	armed := true
	runner.OnChange = func(progress Progress) {
		if armed && progress.Steps[1].State == StepDone && progress.Steps[2].State == StepPending {
			armed = false
			breakDir()
		}
	}
	progress = fresh()
	err = runner.Run(context.Background(), &progress, 1)
	expectFailed("preflight 开始时写不成", err, progress, stepIndex(StepPreflight))
	if progress.Steps[1].State != StepDone || progress.ResumeFrom() != stepIndex(StepLogin) {
		t.Fatalf("preflight 开始时写不成：%+v", progress.Steps[:3])
	}
	runner.OnChange = nil

	// 起跑之前就写不成（目录建不起来）：第一个要跑的步骤记为失败
	progress = fresh()
	err = runner.Run(context.Background(), &progress, 1)
	expectFailed("目录建不起来", err, progress, stepIndex(StepLogin))

	// 记警告时写不成不算失败：这一步结束时的那一次连同警告一起写
	restoreDir()
	steps[StepPreflight] = func(_ context.Context, sc *StepContext) error {
		breakDir()
		sc.Warn("节点没有开启时间同步（NTP）")
		restoreDir()
		return nil
	}
	progress = fresh()
	if err := runner.Run(context.Background(), &progress, 1); err != nil {
		t.Fatalf("记警告时写不成：%v", err)
	}
	saved, exists, err := ReadProgress(path)
	if err != nil || !exists || !jsonEqual(t, saved, progress) || len(saved.Steps[2].Warnings) != 1 || saved.ResumeFrom() != 16 {
		t.Fatalf("记警告时写不成：%v %v %+v", exists, err, saved.Steps[2])
	}
}
