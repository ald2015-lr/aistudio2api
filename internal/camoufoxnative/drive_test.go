package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeDrivePages 在 fakeOnboardingDOMLib 上搭 Drive 授权按钮所在的页面（视口 1280×800），drivePages[名字]() 挂载一页。授权对话框照
// Angular Material 弹层的结构挂在 body 末尾：cdk-overlay-container 里先是盖满视口的遮罩，再是 mat-dialog-container 里的
// ms-auth-request-dialog，操作区 mat-dialog-actions 里取消按钮为 variant="borderless"、确认按钮不是；旧版 History 页的授权按钮只有英文
// aria-label="Allow Drive access"。按钮的 data-name 即期望里的名字；位置固定，scrollIntoView 不改位置。
// 真实 DOM（ms-auth-request-dialog、variant="borderless"）是按上游选择器假设的结构，没有在线核对
const fakeDrivePages = `
Element.prototype.scrollIntoView = function () {};
// place 给元素一个位置
const place = (element, left, top, width, height) => {
  element.rect = {left, top, width, height, right: left + width, bottom: top + height};
  return element;
};
// historyPage 为 History 页的主区域；legacy 为真时页面上有旧版英文 aria-label 的授权按钮
const historyPage = legacy => place(h('ms-app', {}, h('main', {}, h('h1', {}, 'History'),
  legacy ? place(h('button', {'aria-label': 'Allow Drive access', 'data-name': 'legacy'}, 'Allow Drive access'), 100, 200, 180, 36) : h('p', {}, ''))),
  0, 0, 1280, 800);
// dialog 为一个弹层对话框（component 为对话框组件名，默认授权对话框）：遮罩盖满视口，actions 为操作区里的按钮
const dialog = (title, actions, component = 'ms-auth-request-dialog') => h('div', {class: 'cdk-overlay-container'},
  place(h('div', {class: 'cdk-overlay-backdrop cdk-overlay-backdrop-showing'}), 0, 0, 1280, 800),
  h('div', {class: 'cdk-global-overlay-wrapper'}, place(h('mat-dialog-container', {role: 'dialog'},
    h(component, {}, h('h2', {'mat-dialog-title': ''}, title), h('mat-dialog-actions', {}, ...actions))), 400, 250, 560, 220)));
// action 为操作区里的第 index 个按钮（从左往右排，宽 90、高 36）
const action = (index, attributes, text) => place(h('button', Object.assign({'ms-button': ''}, attributes), text), 600 + index * 100, 410, 90, 36);
const cancel = text => action(0, {variant: 'borderless', 'data-name': 'cancel'}, text);
const drivePages = {
  // 中文界面：取消（borderless）在前、允许在后
  zh: () => mount(h('body', {}, historyPage(false), dialog('允许 Google AI Studio 访问您的 Google 云端硬盘？',
    [cancel('取消'), action(1, {variant: 'filled', 'data-name': 'allow'}, '允许')])), '/library'),
  // 英文界面，按钮没有 aria-label（确认按钮也没有 variant）
  en: () => mount(h('body', {}, historyPage(false), dialog('Allow Google AI Studio to access your Google Drive?',
    [cancel('Cancel'), action(1, {'data-name': 'allow'}, 'Allow')])), '/library'),
  // 旧版：History 页上只有英文 aria-label 的按钮，没有对话框
  legacy: () => mount(h('body', {}, historyPage(true)), '/library'),
  // 旧版按钮被授权对话框的遮罩盖住：点对话框里的确认按钮
  covered: () => mount(h('body', {}, historyPage(true), dialog('允许 Google AI Studio 访问您的 Google 云端硬盘？',
    [cancel('取消'), action(1, {variant: 'filled', 'data-name': 'allow'}, '允许')])), '/library'),
  // 确认按钮前面有一个宽高为 0、图标溢出到外面的同类按钮（中心点落在它自己的图标上）：跳过它
  zero: () => mount(h('body', {}, historyPage(false), dialog('允许 Google AI Studio 访问您的 Google 云端硬盘？', [cancel('取消'),
    place(h('button', {'ms-button': '', 'data-name': 'zero'}, place(h('mat-icon', {'data-name': 'zero-icon'}, 'check'), 700, 410, 24, 24)), 700, 410, 0, 0),
    action(2, {variant: 'filled', 'data-name': 'allow'}, '允许')])), '/library'),
  // 确认按钮隐藏（display:none，没有尺寸）
  hidden: () => mount(h('body', {}, historyPage(false), dialog('允许 Google AI Studio 访问您的 Google 云端硬盘？',
    [cancel('取消'), place(h('button', {'ms-button': '', hidden: '', 'data-name': 'allow'}, '允许'), 0, 0, 0, 0)])), '/library'),
  // 确认按钮占着位置但 visibility:hidden（命中测试落到它下面的对话框上）
  invisible: () => mount(h('body', {}, historyPage(false), dialog('允许 Google AI Studio 访问您的 Google 云端硬盘？',
    [cancel('取消'), action(1, {style: 'visibility: hidden', 'data-name': 'allow'}, '允许')])), '/library'),
  // 授权对话框里只有 borderless 按钮
  borderless: () => mount(h('body', {}, historyPage(false), dialog('允许 Google AI Studio 访问您的 Google 云端硬盘？',
    [cancel('取消'), action(1, {variant: 'borderless', 'data-name': 'learn'}, '了解详情')])), '/library'),
  // 别的对话框（清空对话的确认）里的主按钮不算
  other: () => mount(h('body', {}, historyPage(false), dialog('要放弃未保存的更改吗？',
    [cancel('取消'), action(1, {variant: 'filled', 'data-name': 'discard'}, '放弃并继续')], 'ms-confirm-clear-dialog')), '/prompts/new_chat'),
};
`

// TestDriveAccessButtonExpressionInNode 在 node 里用最小 DOM 替身执行 driveAccessButtonExpression（机器上没有 node 时跳过）：
// 中文、英文授权对话框都取确认按钮、不取 borderless 的取消；旧版英文 aria-label 的按钮照旧能取到，被对话框遮罩盖住时改取对话框里的；
// 宽高为 0、隐藏、visibility:hidden 的按钮不取，只有 borderless 按钮或主按钮在别的对话框里时为 null。去掉宽高判断的表达式在
// zero 一页取到零尺寸按钮，说明这一页检查的正是宽高判断
func TestDriveAccessButtonExpressionInNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("没有 node，跳过 Drive 授权按钮表达式的执行检查")
	}
	const sizeCheck = "box.width > 0 && box.height > 0 && "
	unsized := strings.Replace(driveAccessButtonExpression, sizeCheck, "", 1)
	if unsized == driveAccessButtonExpression {
		t.Fatalf("表达式里没有宽高判断 %q", sizeCheck)
	}
	expressions, _ := json.Marshal(map[string]string{"current": driveAccessButtonExpression, "unsized": unsized})
	script := `
const fs = require('fs');
const expressions = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
` + fakeOnboardingDOMLib + fakeDrivePages + `
const results = {};
for (const name of Object.keys(drivePages)) {
  results[name] = {};
  for (const [label, expression] of Object.entries(expressions)) {
    drivePages[name]();
    let picked = null, error = '';
    try {
      const button = (0, eval)(expression);
      picked = button ? button.getAttribute('data-name') : null;
    } catch (failure) {
      error = String(failure);
    }
    results[name][label] = {picked, error, clicks: clicks.slice()};
  }
}
console.log(JSON.stringify(results));
`
	directory := t.TempDir()
	expressionsPath := filepath.Join(directory, "expressions.json")
	scriptPath := filepath.Join(directory, "drive.js")
	if err := os.WriteFile(expressionsPath, expressions, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(node, scriptPath, expressionsPath).CombinedOutput()
	if err != nil {
		t.Fatalf("node 执行 Drive 授权按钮表达式失败: %v\n%s", err, output)
	}
	type pick struct {
		Picked *string
		Error  string
		Clicks []string
	}
	var results map[string]map[string]pick
	if err := json.Unmarshal(output, &results); err != nil {
		t.Fatalf("node 输出无法解析: %v\n%s", err, output)
	}
	cases := []struct {
		page string
		// want 为期望取到的按钮，为空时应为 null
		want string
	}{
		{page: "zh", want: "allow"},
		{page: "en", want: "allow"},
		{page: "legacy", want: "legacy"},
		{page: "covered", want: "allow"},
		{page: "zero", want: "allow"},
		{page: "hidden"},
		{page: "invisible"},
		{page: "borderless"},
		{page: "other"},
	}
	if len(results) != len(cases) {
		t.Fatalf("场景数 %d，期望 %d：%s", len(results), len(cases), output)
	}
	for _, item := range cases {
		got, ok := results[item.page]["current"]
		if !ok {
			t.Fatalf("缺少场景 %s：%s", item.page, output)
		}
		if got.Error != "" {
			t.Fatalf("场景 %s：表达式不应抛错，得到 %s", item.page, got.Error)
		}
		if len(got.Clicks) != 0 {
			t.Fatalf("场景 %s：表达式只应找按钮、不应点击，点了 %v", item.page, got.Clicks)
		}
		picked := ""
		if got.Picked != nil {
			picked = *got.Picked
		}
		if picked != item.want {
			t.Fatalf("场景 %s：取到 %q，期望 %q", item.page, picked, item.want)
		}
	}
	if got := results["zero"]["unsized"]; got.Error != "" || got.Picked == nil || *got.Picked != "zero" {
		t.Fatalf("去掉宽高判断后 zero 一页应取到零尺寸按钮（这一页才检查得到宽高判断），得到 %+v", got)
	}
}

// fakeDriveClickSite 为 clickWhenPresent 的执行检查：假浏览器收到 input.performActions 时按指针坐标在页面上命中测试，点击那里的元素
// （照真实浏览器：点到的是坐标处最上层的元素）
const fakeDriveClickSite = `
globalThis.__pointerClick = (x, y) => {
  const target = document.elementFromPoint(x, y);
  if (target) target.click();
  return target ? (target.getAttribute('data-name') || target.localName) : '';
};
const beforeEvaluate = () => {};
const report = () => ({clicks});
`

// pointerActionPoint 取 input.performActions 里指针移动的坐标
func pointerActionPoint(params map[string]any) (int, int, bool) {
	sources, _ := params["actions"].([]any)
	for _, source := range sources {
		value, _ := source.(map[string]any)
		steps, _ := value["actions"].([]any)
		for _, step := range steps {
			action, _ := step.(map[string]any)
			x, okX := action["x"].(float64)
			y, okY := action["y"].(float64)
			if action["type"] == "pointerMove" && okX && okY {
				return int(x), int(y), true
			}
		}
	}
	return 0, 0, false
}

// TestDriveAccessButtonPointerClickInNode 照 authorizeDrive 的调用跑 clickWhenPresent（Go 侧求值、取中心点、发真实指针动作都经假浏览器
// 转到 node 里的页面）：中文、英文对话框与旧版按钮都只发一次指针动作，点在确认按钮上（旧版按钮被遮罩盖住、确认按钮前面有零尺寸按钮时
// 点对话框里的确认按钮）；确认按钮隐藏或不可见时一直找不到、不发指针动作，到期限返回 context.DeadlineExceeded
func TestDriveAccessButtonPointerClickInNode(t *testing.T) {
	cases := []struct {
		page string
		// clicked 为期望点到的按钮，为空时不应点击
		clicked string
	}{
		{page: "zh", clicked: "allow"},
		{page: "en", clicked: "allow"},
		{page: "legacy", clicked: "legacy"},
		{page: "covered", clicked: "allow"},
		{page: "zero", clicked: "allow"},
		{page: "hidden"},
		{page: "invisible"},
	}
	for _, item := range cases {
		t.Run(item.page, func(t *testing.T) {
			process := startOnboardingNode(t, fakeDrivePages+fakeDriveClickSite+"drivePages["+jsString(item.page)+"]();\n")
			page := newFakeBiDiPageWithHooks(t, process.evaluate, fakeEvaluate{value: fakeSnapshot}, fakeBiDiHooks{
				command: func(method string, params map[string]any) []map[string]any {
					if method == "input.performActions" {
						if x, y, ok := pointerActionPoint(params); ok {
							process.evaluate(fmt.Sprintf("__pointerClick(%d, %d)", x, y))
						}
					}
					return nil
				},
			})
			session := &loginSession{client: page.client, contextID: "ctx-1"}
			timeout := 10 * time.Second
			if item.clicked == "" {
				timeout = time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			err := session.clickWhenPresent(ctx, session.contextID, driveAccessButtonExpression)
			var report struct{ Clicks []string }
			reported := process.evaluate("__report")
			if text, ok := reported.value.(string); !ok || json.Unmarshal([]byte(text), &report) != nil {
				t.Fatalf("读取页面记录失败: %+v", reported)
			}
			actions := page.commandMethods("script.evaluate")
			if item.clicked == "" {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("找不到可点的按钮时应等到期限，得到 %v", err)
				}
				if len(actions) != 0 || len(report.Clicks) != 0 {
					t.Fatalf("按钮不可见时不应点击：命令 %v，点击 %v", actions, report.Clicks)
				}
				return
			}
			if err != nil {
				t.Fatalf("应点到 %s: %v", item.clicked, err)
			}
			if !slices.Equal(actions, []string{"input.performActions"}) || !slices.Equal(report.Clicks, []string{item.clicked}) {
				t.Fatalf("命令 %v，点击 %v，期望只发一次指针动作、点在 %s 上", actions, report.Clicks, item.clicked)
			}
		})
	}
}
