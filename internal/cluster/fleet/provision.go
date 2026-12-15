package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// ProgressVersion 为 provision.json 的格式版本
const ProgressVersion = 1

// 装机步骤的名字（§0.8，顺序即执行顺序）
const (
	StepProbe          = "probe"
	StepLogin          = "login"
	StepPreflight      = "preflight"
	StepRootSetup      = "root-setup"
	StepVerifyKey      = "verify-key"
	StepBundle         = "bundle"
	StepWriteEnv       = "write-env"
	StepWriteNodeJSON  = "write-node-json"
	StepWriteLaunchEnv = "write-launch-env"
	StepEnable         = "enable"
	StepStart          = "start"
	StepCheckDeps      = "check-deps"
	StepReadAdminToken = "read-admin-token"
	StepConnect        = "connect"
	StepProxyCheck     = "proxy-check"
	StepEnvParity      = "env-parity"
)

// 步骤的状态
const (
	StepPending = "pending"
	StepRunning = "running"
	StepDone    = "done"
	StepFailed  = "failed"
	StepSkipped = "skipped"
)

// 步骤失败的类别（Step.Category，§0.8）
const (
	CategoryAuthFailed     = "auth_failed"
	CategoryHostKeyChanged = "host_key_changed"
	CategoryHostKeyUnknown = "host_key_unknown"
	CategoryNetwork        = "network"
	CategoryPreflight      = "preflight"
	CategoryRootScript     = "root_script"
	CategoryDispatcher     = "dispatcher"
	CategoryBundle         = "bundle"
	CategoryEnvRender      = "env_render"
	CategoryStartTimeout   = "start_timeout"
	CategoryStartFailed    = "start_failed"
	CategoryDepsMissing    = "deps_missing"
	CategoryNodeStatus     = "node_status"
	CategoryProxyCheck     = "proxy_check"
	CategoryInterrupted    = "interrupted"
	CategoryInternal       = "internal"
	CategoryKeyRefused     = "key_refused"
)

// MaxOutputLines 为每一步保留的输出行数（末尾的）
const MaxOutputLines = 200

// InterruptedText 为被中断的步骤的错误（主控重启、关闭了主控模式或装机被取消；D18）
const InterruptedText = "装机被中断（主控重启或关闭了主控模式），请重试"

// StepInfo 为一个装机步骤的定义
type StepInfo struct {
	Name string
	// NeedRoot 为这一步要用 root 密码（重试时要重新输入，从 login 起重跑，D18）
	NeedRoot bool
}

// stepPlan 为装机的 16 步（§0.8）：probe 到 verify-key 要用 root 密码
var stepPlan = []StepInfo{
	{StepProbe, true}, {StepLogin, true}, {StepPreflight, true}, {StepRootSetup, true}, {StepVerifyKey, true},
	{StepBundle, false}, {StepWriteEnv, false}, {StepWriteNodeJSON, false}, {StepWriteLaunchEnv, false},
	{StepEnable, false}, {StepStart, false}, {StepCheckDeps, false}, {StepReadAdminToken, false},
	{StepConnect, false}, {StepProxyCheck, false}, {StepEnvParity, false},
}

// Steps 返回装机的 16 步（§0.8 的顺序；每次返回新的切片）
func Steps() []StepInfo { return slices.Clone(stepPlan) }

// stepStates 为合法的步骤状态
var stepStates = []string{StepPending, StepRunning, StepDone, StepFailed, StepSkipped}

// stepCategories 为合法的失败类别
var stepCategories = []string{
	CategoryAuthFailed, CategoryHostKeyChanged, CategoryHostKeyUnknown, CategoryNetwork, CategoryPreflight, CategoryRootScript,
	CategoryDispatcher, CategoryBundle, CategoryEnvRender, CategoryStartTimeout, CategoryStartFailed, CategoryDepsMissing,
	CategoryNodeStatus, CategoryProxyCheck, CategoryInterrupted, CategoryInternal, CategoryKeyRefused,
}

// Step 为 provision.json 里的一步。文字都已打码、不带主控上的绝对路径
type Step struct {
	Name     string `json:"name"`
	State    string `json:"state"` // pending | running | done | failed | skipped
	Category string `json:"category,omitempty"`
	// Error 为失败的原因（中文一句，已打码、不带绝对路径，不含 | 与换行）
	Error    string    `json:"error,omitempty"`
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
	// Output 为打码后标准输出与标准错误的末尾 200 行，每行至多 1000 字符（先整行打码再截断，D54）
	Output   []string `json:"output,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// Note 为说明（skipped 的原因等）
	Note     string `json:"note,omitempty"`
	NeedRoot bool   `json:"need_root,omitempty"`
}

// Progress 为一台节点的装机进度（runtime/cluster/nodes/<id>/provision.json，0600）
type Progress struct {
	Version int       `json:"version"`
	Steps   []Step    `json:"steps"`
	Updated time.Time `json:"updated"`
}

// NewProgress 返回全部 16 步都是 pending 的进度
func NewProgress() Progress {
	steps := make([]Step, len(stepPlan))
	for index, info := range stepPlan {
		steps[index] = Step{Name: info.Name, State: StepPending, NeedRoot: info.NeedRoot}
	}
	return Progress{Version: ProgressVersion, Steps: steps}
}

// ReadProgress 读 provision.json：不存在时 exists 为假、不报错；版本、步骤（名字、顺序、要不要 root）与状态、类别不对时报错。
// 错误不带绝对路径
func ReadProgress(path string) (progress Progress, exists bool, err error) {
	exists, err = cluster.ReadJSON(path, &progress)
	if err != nil || !exists {
		return Progress{}, exists, err
	}
	if err := progress.validate(); err != nil {
		return Progress{}, true, fmt.Errorf("%s 的内容不对: %w", filepath.Base(path), err)
	}
	return progress, true, nil
}

// validate 检查进度的格式：版本、16 步的名字与顺序、need_root、状态与类别
func (p Progress) validate() error {
	if p.Version != ProgressVersion {
		return fmt.Errorf("版本 %d 不认识", p.Version)
	}
	if len(p.Steps) != len(stepPlan) {
		return fmt.Errorf("有 %d 步（应为 %d 步）", len(p.Steps), len(stepPlan))
	}
	for index, step := range p.Steps {
		if step.Name != stepPlan[index].Name || step.NeedRoot != stepPlan[index].NeedRoot {
			return fmt.Errorf("第 %d 步不是 %s", index+1, stepPlan[index].Name)
		}
		if !slices.Contains(stepStates, step.State) {
			return fmt.Errorf("第 %d 步的状态不认识", index+1)
		}
		if step.Category != "" && !slices.Contains(stepCategories, step.Category) {
			return fmt.Errorf("第 %d 步的失败类别不认识", index+1)
		}
	}
	return nil
}

// MarkInterrupted 只在这台节点没有装机在跑时调用（主控启动、打开主控模式时；关闭时装机的 goroutine 已经退出）：把停在 running
// 的步骤（主控重启或关闭了主控模式时正在跑的）标为失败、类别 interrupted（need_root 照旧）；这之后仍没有失败的步骤、却有没完成
// （不是 done 也不是 skipped）的步骤时，把第一个没完成的步骤同样标为被中断。后一种是主控在两次写 provision.json 之间退出留下的：
// 上一步记为 done 之后、下一步记为 running 之前，或添加时写出进度之后、装机还没开始。不标的话进度停在没有失败步骤的样子，重试
// 没有可以起跑的步骤（所以调用方在添加时要把 probe 记为 done，进度里不留不会再跑的 pending 步骤）。返回有没有改动（有改动时
// Updated 改为 now）
func (p *Progress) MarkInterrupted(now time.Time) bool {
	changed := false
	interrupt := func(step *Step) {
		if step.Started.IsZero() {
			step.Started = now
		}
		step.State, step.Category, step.Error, step.Finished = StepFailed, CategoryInterrupted, InterruptedText, now
		changed = true
	}
	for index := range p.Steps {
		if p.Steps[index].State == StepRunning {
			interrupt(&p.Steps[index])
		}
	}
	if _, _, failed := p.FirstFailed(); !failed {
		if index := p.ResumeFrom(); index < len(p.Steps) {
			interrupt(&p.Steps[index])
		}
	}
	if changed {
		p.Updated = now
	}
	return changed
}

// FirstFailed 返回第一个失败的步骤与它的序号（从 0 起）；没有时 ok 为假
func (p Progress) FirstFailed() (int, Step, bool) {
	for index, step := range p.Steps {
		if step.State == StepFailed {
			return index, step, true
		}
	}
	return -1, Step{}, false
}

// ResumeFrom 返回重试时从哪一步起跑（D18）：失败的步骤要用 root 密码时从 login 起（root 的每一步都可以重跑；失败的是 login 之前的
// probe 时从 probe 起，免得它一直停在失败），否则从失败的那一步起；没有失败的步骤时为第一个没有完成（不是 done 也不是 skipped）的
// 步骤，都完成了为步骤数
func (p Progress) ResumeFrom() int {
	if index, step, ok := p.FirstFailed(); ok {
		if step.NeedRoot {
			return min(index, stepIndex(StepLogin))
		}
		return index
	}
	for index, step := range p.Steps {
		if step.State != StepDone && step.State != StepSkipped {
			return index
		}
	}
	return len(p.Steps)
}

// stepIndex 返回步骤名的序号
func stepIndex(name string) int {
	return slices.IndexFunc(stepPlan, func(info StepInfo) bool { return info.Name == name })
}

// clone 返回进度的深拷贝（交给 OnChange 的，之后 Runner 再改也不影响它）
func (p Progress) clone() Progress {
	copied := p
	copied.Steps = make([]Step, len(p.Steps))
	for index, step := range p.Steps {
		step.Output = slices.Clone(step.Output)
		step.Warnings = slices.Clone(step.Warnings)
		copied.Steps[index] = step
	}
	return copied
}

// StepError 为步骤失败的类别与原因：Text 由调用方打码（中文一句）；Runner 写进 provision.json 之前再打码一次，并去掉绝对路径
type StepError struct {
	Category, Text string
}

func (e *StepError) Error() string { return e.Text }

// skipError 为步骤跳过（SkipStep 返回的）
type skipError struct{ note string }

func (e *skipError) Error() string { return "跳过：" + e.note }

// SkipStep 返回让 Runner 把这一步记为 skipped 的错误，note 为跳过的原因（写进 Step.Note）
func SkipStep(note string) error { return &skipError{note: note} }

// StepContext 为交给每一步的上下文
type StepContext struct {
	// Output 收这一步的标准输出与标准错误：整行打码之后截到 1000 个字符，只留末尾 200 行（D54）。约定：秘密要在可能含它的内容
	// 写进 Output 之前登记到 Runner 的打码器。一行在交出时就打码、截断；之后才登记的秘密只能靠 Runner 存之前的第二次打码换掉，
	// 而那时这一行已经截断，跨过第 1000 个字符的秘密只剩前半截、认不出来（读管理令牌按 D53 解析，不把原文写进输出）
	Output *OutputBuffer
	// Warn 记一条警告（不让这一步失败），Note 记说明；两者都立即写进 provision.json
	Warn func(string)
	Note func(string)
}

// StepFunc 为一步的实现：返回 nil 为完成，SkipStep(…) 为跳过，*StepError（可以包在别的错误里）为带类别的失败，其他错误按
// ErrorCategory 归类（归不了类的为 internal），原因为错误的全文（去掉绝对路径、打码）；ctx 取消之后返回的错误一律记为 interrupted
type StepFunc func(ctx context.Context, sc *StepContext) error

// Runner 依次执行装机步骤，每次状态变化都原子写 provision.json（0600）并调用 OnChange
type Runner struct {
	// Path 为 nodes/<id>/provision.json（所在目录不存在时建成 0700）
	Path string
	// Redactor 为写进进度之前的打码器（nil 时用零值的打码器：没有登记的秘密，只按模式打码）
	Redactor *cluster.Redactor
	// Now 为时钟（nil 为 time.Now）
	Now func() time.Time
	// OnChange 在每次写好 provision.json 之后调用（发 cluster 事件），拿到的是深拷贝
	OnChange func(Progress)
	// Steps 为各步的实现（按步骤名）；没有实现的步骤记为 internal 失败
	Steps map[string]StepFunc
	// Roots 为 cluster.Pathless 的根：错误与输出里出现的这些目录写成目录名
	Roots []string
}

// Run 从第 from 步（从 0 起）跑到最后一步。第 from 步及之后要跑的是要用 root 密码的步骤（root 的每一步都可以重跑，D18）与没有
// 完成（不是 done 也不是 skipped）的步骤；已经 done 或 skipped 的、不要 root 的步骤原样保留（不重置、不执行，输出、警告与说明
// 不动）。要重跑这样的一步，调用方先把它设为 pending：D63 的重新授权把 connect 设为 pending 再从 login 起跑，就绪的节点只重跑
// root 的 4 步与 connect。D18 的重试不受影响：失败的那一步之后的步骤本来就是 pending。
// 要跑的步骤先重置为 pending，之后每一步开始、结束（完成、跳过、失败）与记警告、说明时都写一次 provision.json。某一步失败时停下，
// 返回 *StepError（类别与打过码的原因；步骤名见 FirstFailed）。ctx 取消时正在跑的（或下一步还没开始的）步骤记为失败、类别
// interrupted。写 provision.json 失败时停下：正要记的那一步记为失败、类别 internal（尽力再写一次），返回 *StepError，内存里的进度
// 总有失败的步骤可以重试
func (r *Runner) Run(ctx context.Context, p *Progress, from int) error {
	if err := p.validate(); err != nil {
		return &StepError{Category: CategoryInternal, Text: "装机进度的格式不对：" + err.Error()}
	}
	if from < 0 || from > len(p.Steps) {
		return &StepError{Category: CategoryInternal, Text: fmt.Sprintf("装机从第 %d 步起跑不对", from+1)}
	}
	run := make([]bool, len(p.Steps))
	first := -1
	for index := from; index < len(p.Steps); index++ {
		step := p.Steps[index]
		if !step.NeedRoot && (step.State == StepDone || step.State == StepSkipped) {
			continue
		}
		p.Steps[index] = Step{Name: step.Name, State: StepPending, NeedRoot: step.NeedRoot}
		run[index] = true
		if first < 0 {
			first = index
		}
	}
	err := r.ensureDir()
	if err == nil {
		err = r.save(p)
	}
	if err != nil {
		if first < 0 {
			return &StepError{Category: CategoryInternal, Text: r.cleanText(err.Error())}
		}
		return r.saveFailed(p, first, err)
	}
	for index := from; index < len(p.Steps); index++ {
		if !run[index] {
			continue
		}
		if err := r.runStep(ctx, p, index); err != nil {
			return err
		}
	}
	return nil
}

// ensureDir 建 provision.json 所在的目录（0700）
func (r *Runner) ensureDir() error {
	if _, err := cluster.EnsureDir(filepath.Dir(r.Path)); err != nil {
		return r.pathless(fmt.Errorf("装机进度的目录: %w", err))
	}
	return nil
}

// saveFailed 在写 provision.json 失败时把第 index 步记为失败（类别 internal，原因为去掉路径、打过码的写入错误），尽力再写一次
// （多半也写不成，但内存里的进度有了失败的步骤，FirstFailed 与 ResumeFrom 看得到），返回 *StepError
func (r *Runner) saveFailed(p *Progress, index int, err error) error {
	text := r.cleanText(err.Error())
	step := &p.Steps[index]
	now := r.now()
	if step.Started.IsZero() {
		step.Started = now
	}
	step.State, step.Category, step.Error, step.Finished = StepFailed, CategoryInternal, text, now
	_ = r.save(p)
	return &StepError{Category: CategoryInternal, Text: text}
}

// runStep 跑第 index 步并记下结果
func (r *Runner) runStep(ctx context.Context, p *Progress, index int) error {
	step := &p.Steps[index]
	if ctx.Err() != nil {
		now := r.now()
		step.State, step.Started, step.Finished = StepFailed, now, now
		step.Category, step.Error = CategoryInterrupted, InterruptedText
		if err := r.save(p); err != nil {
			return r.saveFailed(p, index, err)
		}
		return &StepError{Category: CategoryInterrupted, Text: InterruptedText}
	}
	step.State, step.Started = StepRunning, r.now()
	if err := r.save(p); err != nil {
		return r.saveFailed(p, index, err)
	}
	output := NewOutputBuffer(r.redactor())
	// mu 保护 Warn、Note 与这一步结束时的记录（步骤里另开的 goroutine 也可能调 Warn）；finished 之后的 Warn、Note 不再记。记警告、
	// 说明时写不成 provision.json 不算失败：这一步结束时的那一次连同它们一起写（那一次也写不成时这一步记为失败）
	var mu sync.Mutex
	finished := false
	record := func(change func()) {
		mu.Lock()
		defer mu.Unlock()
		if finished {
			return
		}
		change()
		_ = r.save(p)
	}
	sc := &StepContext{
		Output: output,
		Warn:   func(text string) { record(func() { step.Warnings = append(step.Warnings, r.cleanText(text)) }) },
		Note:   func(text string) { record(func() { step.Note = r.cleanText(text) }) },
	}
	var err error
	if run := r.Steps[step.Name]; run != nil {
		err = run(ctx, sc)
	} else {
		err = &StepError{Category: CategoryInternal, Text: "装机步骤 " + step.Name + " 没有实现"}
	}
	mu.Lock()
	defer mu.Unlock()
	finished = true
	output.Close()
	step.Output = r.cleanLines(output.Lines())
	step.Finished = r.now()
	var skip *skipError
	var failure *StepError
	switch {
	case err == nil:
		step.State = StepDone
	case errors.As(err, &skip):
		step.State = StepSkipped
		step.Note = r.cleanText(skip.note)
	case ctx.Err() != nil:
		step.State, step.Category, step.Error = StepFailed, CategoryInterrupted, InterruptedText
		failure = &StepError{Category: CategoryInterrupted, Text: InterruptedText}
	default:
		category := ErrorCategory(err)
		var typed *StepError
		if errors.As(err, &typed) {
			category = typed.Category
		}
		if !slices.Contains(stepCategories, category) {
			category = CategoryInternal
		}
		text := r.cleanText(r.pathless(err).Error())
		if strings.TrimSpace(text) == "" {
			text = "装机步骤 " + step.Name + " 失败"
		}
		step.State, step.Category, step.Error = StepFailed, category, text
		failure = &StepError{Category: category, Text: text}
	}
	if err := r.save(p); err != nil {
		return r.saveFailed(p, index, err)
	}
	if failure != nil {
		return failure
	}
	return nil
}

// save 原子写 provision.json（Updated 改为现在）并调用 OnChange
func (r *Runner) save(p *Progress) error {
	p.Updated = r.now()
	if err := WriteProgress(r.Path, *p); err != nil {
		if errors.Is(err, errProgressEncode) {
			return &StepError{Category: CategoryInternal, Text: "编码装机进度失败"}
		}
		return r.pathless(fmt.Errorf("保存装机进度: %w", err))
	}
	if r.OnChange != nil {
		r.OnChange(p.clone())
	}
	return nil
}

// errProgressEncode 为装机进度编码失败
var errProgressEncode = errors.New("编码装机进度失败")

// WriteProgress 把进度原子写进 path（provision.json，0600；缩进两格、末尾换行，与 Runner 写的相同），所在目录由调用方建好。
// 主控启动时把停下的装机标为中断之后用它写回（Progress.MarkInterrupted）
func WriteProgress(path string, p Progress) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return errProgressEncode
	}
	return cluster.WriteFileAtomic(path, append(data, '\n'))
}

// now 返回 Runner 的当前时间
func (r *Runner) now() time.Time {
	if r.Now == nil {
		return time.Now()
	}
	return r.Now()
}

// pathless 去掉错误里主控上的绝对路径（Roots 下的写成目录名，其余只留最后两级）
func (r *Runner) pathless(err error) error {
	return cluster.Pathless(err, r.Roots...)
}

// cleanText 把要存的一句话打码、去掉 Roots 的绝对路径，换行与 | 换掉（日志行用 | 分段），截到 MaxOutputLineChars 个字符
func (r *Runner) cleanText(text string) string {
	text = r.scrubRoots(r.redact(text))
	text = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "|", "｜").Replace(text)
	return cluster.CutChars(text, cluster.MaxOutputLineChars)
}

// cleanLines 把输出的每一行再打码一次、去掉 Roots 的绝对路径。第二次打码只是兜底：这一步里才登记的秘密，整段落在截断之后的行里
// 时换得掉，跨过第 1000 个字符的只剩前半截、认不出来（所以秘密要先登记再写进输出，见 StepContext.Output）
func (r *Runner) cleanLines(lines []string) []string {
	if len(lines) == 0 {
		return nil
	}
	cleaned := make([]string, len(lines))
	for index, line := range lines {
		cleaned[index] = r.scrubRoots(r.redact(line))
	}
	return cleaned
}

// redactor 返回 Runner 的打码器（Redactor 为 nil 时为零值的打码器：没有登记的秘密，只按模式打码）
func (r *Runner) redactor() *cluster.Redactor {
	if r.Redactor == nil {
		return &cluster.Redactor{}
	}
	return r.Redactor
}

// redact 用 Runner 的打码器打码
func (r *Runner) redact(text string) string {
	return r.redactor().RedactString(text)
}

// scrubRoots 把文字里出现的 Roots 写成它的目录名（长的先换）。一行输出在第 1000 个字符处截断时，截在一半的根目录认不出来
func (r *Runner) scrubRoots(text string) string {
	roots := make([]string, 0, len(r.Roots))
	for _, root := range r.Roots {
		if root = filepath.Clean(root); filepath.IsAbs(root) && filepath.Dir(root) != root {
			roots = append(roots, root)
		}
	}
	sort.Slice(roots, func(left, right int) bool { return len(roots[left]) > len(roots[right]) })
	for _, root := range roots {
		text = strings.ReplaceAll(text, root, filepath.Base(root))
	}
	return text
}

// OutputBuffer 收一步的输出：拼成整行、整行打码之后截到 1000 个字符（cluster.LineWriter，D54），只留末尾 MaxOutputLines 行。
// Write 与 NewStream 交出的写入端可以并发使用（标准输出与标准错误各用一个写入端，免得两路的半行拼在一起）。零值不可用，用
// NewOutputBuffer
type OutputBuffer struct {
	redactor *cluster.Redactor
	mu       sync.Mutex
	lines    []string
	// next 为环里下一行写到的位置（lines 满了之后）
	next int
	// main 为 Write 用的写入端
	main *outputStream
	// streams 为 NewStream 交出的写入端（Close 时一起交出最后的半行）
	streams []*outputStream
}

// NewOutputBuffer 返回用 redactor 打码的 OutputBuffer（redactor 为 nil 时用零值的打码器：没有登记的秘密，只按模式打码）
func NewOutputBuffer(redactor *cluster.Redactor) *OutputBuffer {
	if redactor == nil {
		redactor = &cluster.Redactor{}
	}
	buffer := &OutputBuffer{redactor: redactor}
	buffer.main = buffer.newStream()
	return buffer
}

// outputStream 为 OutputBuffer 的一个写入端
type outputStream struct {
	mu     sync.Mutex
	writer *cluster.LineWriter
}

func (s *outputStream) Write(data []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writer.Write(data)
}

func (s *outputStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writer.Close()
}

// newStream 返回新的写入端
func (b *OutputBuffer) newStream() *outputStream {
	return &outputStream{writer: cluster.NewLineWriter(b.redactor, b.appendLine)}
}

// NewStream 返回另一个写入端（自己拼行，交出的行与 Write 的进同一个环）
func (b *OutputBuffer) NewStream() io.WriteCloser {
	stream := b.newStream()
	b.mu.Lock()
	b.streams = append(b.streams, stream)
	b.mu.Unlock()
	return stream
}

// Write 写进默认的写入端；总是返回 len(data), nil
func (b *OutputBuffer) Write(data []byte) (int, error) {
	return b.main.Write(data)
}

// Close 交出各写入端最后没有换行的半行
func (b *OutputBuffer) Close() error {
	b.mu.Lock()
	streams := append([]*outputStream{b.main}, b.streams...)
	b.mu.Unlock()
	for _, stream := range streams {
		stream.Close()
	}
	return nil
}

// appendLine 把一行放进环
func (b *OutputBuffer) appendLine(line string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.lines) < MaxOutputLines {
		b.lines = append(b.lines, line)
		return
	}
	b.lines[b.next] = line
	b.next = (b.next + 1) % MaxOutputLines
}

// Lines 返回环里的行（从旧到新）
func (b *OutputBuffer) Lines() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	lines := make([]string, 0, len(b.lines))
	lines = append(lines, b.lines[b.next:]...)
	return append(lines, b.lines[:b.next]...)
}
