package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// 试用档两项设置（TRIAL_PLAN_MODE、TRIAL_PLAN_RECHECK_DAYS，见 trial_plan.go）：读取、无效项、写回、JSON 往返，以及两份 README 与 .env.example
// 写明键名、默认值与要点（只在测试里读文件，不联网、不改文件）

// writeTrialPlanEnv 写一份只有给定行的 .env，返回路径
func writeTrialPlanEnv(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// trialPlanInvalid 返回无效项里这个键的一项（没有时 ok 为假）
func trialPlanInvalid(cfg Config, key string) (InvalidValue, bool) {
	index := slices.IndexFunc(cfg.Invalid, func(item InvalidValue) bool { return item.Key == key })
	if index < 0 {
		return InvalidValue{}, false
	}
	return cfg.Invalid[index], true
}

// TestTrialPlanDefaults 默认 learn、7；空值沿用默认；off 与 0 照写
func TestTrialPlanDefaults(t *testing.T) {
	defaults := Default()
	if defaults.TrialPlanMode != TrialPlanModeLearn || defaults.TrialPlanRecheckDays != 7 {
		t.Fatalf("默认值 = %q、%d，期望 learn、7", defaults.TrialPlanMode, defaults.TrialPlanRecheckDays)
	}
	cfg, err := Load(writeTrialPlanEnv(t, "TRIAL_PLAN_MODE=", "TRIAL_PLAN_RECHECK_DAYS="))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TrialPlanMode != TrialPlanModeLearn || cfg.TrialPlanRecheckDays != 7 || len(cfg.Invalid) != 0 {
		t.Fatalf("空值读成 %q、%d，无效项 %v", cfg.TrialPlanMode, cfg.TrialPlanRecheckDays, cfg.Invalid)
	}
	cfg, err = Load(writeTrialPlanEnv(t, "TRIAL_PLAN_MODE= OFF ", "TRIAL_PLAN_RECHECK_DAYS=0"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TrialPlanMode != TrialPlanModeOff || cfg.TrialPlanRecheckDays != 0 || len(cfg.Invalid) != 0 || !TrialPlanOff(cfg.TrialPlanMode) {
		t.Fatalf("off、0 读成 %q、%d，无效项 %v", cfg.TrialPlanMode, cfg.TrialPlanRecheckDays, cfg.Invalid)
	}
}

// TestTrialPlanAutoAndInvalid auto 按 learn 处理并记入无效项（原值照记）；其他写法与超出范围的天数按默认值并记入无效项；管理页保存时 Validate 拒绝
func TestTrialPlanAutoAndInvalid(t *testing.T) {
	cfg, err := Load(writeTrialPlanEnv(t, "TRIAL_PLAN_MODE=auto"))
	if err != nil {
		t.Fatal(err)
	}
	item, ok := trialPlanInvalid(cfg, "TRIAL_PLAN_MODE")
	if cfg.TrialPlanMode != TrialPlanModeLearn || TrialPlanOff(cfg.TrialPlanMode) || !ok || item.Value != "auto" || !strings.Contains(item.Reason, "learn") {
		t.Fatalf("auto 读成 %q，无效项 %+v（%t）", cfg.TrialPlanMode, item, ok)
	}
	cfg, err = Load(writeTrialPlanEnv(t, "TRIAL_PLAN_MODE=paid", "TRIAL_PLAN_RECHECK_DAYS=91"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TrialPlanMode != TrialPlanModeLearn || cfg.TrialPlanRecheckDays != 7 {
		t.Fatalf("无效写法读成 %q、%d，期望按默认 learn、7", cfg.TrialPlanMode, cfg.TrialPlanRecheckDays)
	}
	for _, key := range []string{"TRIAL_PLAN_MODE", "TRIAL_PLAN_RECHECK_DAYS"} {
		if _, ok := trialPlanInvalid(cfg, key); !ok {
			t.Errorf("%s 写法无效没有记入无效项：%v", key, cfg.Invalid)
		}
	}
	cfg, err = Load(writeTrialPlanEnv(t, "TRIAL_PLAN_RECHECK_DAYS=-1"))
	if err != nil || cfg.TrialPlanRecheckDays != 7 {
		t.Fatalf("负数天数读成 %d（%v）", cfg.TrialPlanRecheckDays, err)
	}
	for _, mutate := range []func(*Config){
		func(c *Config) { c.TrialPlanMode = "auto" },
		func(c *Config) { c.TrialPlanMode = "paid" },
		func(c *Config) { c.TrialPlanRecheckDays = 91 },
		func(c *Config) { c.TrialPlanRecheckDays = -1 },
	} {
		value := Default()
		mutate(&value)
		if value.Validate() == nil {
			t.Errorf("Validate 应拒绝 %q、%d", value.TrialPlanMode, value.TrialPlanRecheckDays)
		}
	}
}

// TestTrialPlanSaveAndJSON 写回 .env 为规范写法，排在 PAID_ONLY_MODELS 之后；JSON 往返不变，旧数据没有这两个字段时为默认值
func TestTrialPlanSaveAndJSON(t *testing.T) {
	value := Default()
	value.TrialPlanMode, value.TrialPlanRecheckDays = " Off ", 30
	saved := value.saveValues(nil)
	if saved["TRIAL_PLAN_MODE"] != "off" || saved["TRIAL_PLAN_RECHECK_DAYS"] != "30" {
		t.Fatalf("写回的值 = %q、%q", saved["TRIAL_PLAN_MODE"], saved["TRIAL_PLAN_RECHECK_DAYS"])
	}
	keys := envKeys()
	paid := slices.Index(keys, "PAID_ONLY_MODELS")
	if mode, days := slices.Index(keys, "TRIAL_PLAN_MODE"), slices.Index(keys, "TRIAL_PLAN_RECHECK_DAYS"); mode != paid+1 || days != paid+2 {
		t.Fatalf("保存顺序里两项应紧跟 PAID_ONLY_MODELS（%d、%d、%d）", paid, mode, days)
	}
	if slices.Contains(configKeys[:], "TRIAL_PLAN_MODE") || len(keys) != len(configKeys)+2 {
		t.Fatal("两项不在 configKeys 里（取默认值时保存不写）")
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.TrialPlanMode != TrialPlanModeOff || decoded.TrialPlanRecheckDays != 30 {
		t.Fatalf("JSON 往返得到 %q、%d", decoded.TrialPlanMode, decoded.TrialPlanRecheckDays)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "trial_plan_mode")
	delete(fields, "trial_plan_recheck_days")
	legacy, _ := json.Marshal(fields)
	var old Config
	if err := json.Unmarshal(legacy, &old); err != nil {
		t.Fatal(err)
	}
	if old.TrialPlanMode != TrialPlanModeLearn || old.TrialPlanRecheckDays != 7 {
		t.Fatalf("旧数据读成 %q、%d，期望默认 learn、7", old.TrialPlanMode, old.TrialPlanRecheckDays)
	}
}

// TestTrialPlanDocs 两份 README 与 .env.example：键名与默认值（.env.example 各一行，紧跟 PAID_ONLY_MODELS；README 配置表各一行）、
// 与权益规则是两回事、off 照旧走阶梯、auto 暂按 learn、补充池照常借出、重新登录不清
func TestTrialPlanDocs(t *testing.T) {
	values := Default().saveValues(nil)
	if values["TRIAL_PLAN_MODE"] != "learn" || values["TRIAL_PLAN_RECHECK_DAYS"] != "7" {
		t.Fatalf("默认值变了（%q、%q），同步 README、.env.example 与这个测试", values["TRIAL_PLAN_MODE"], values["TRIAL_PLAN_RECHECK_DAYS"])
	}
	docs := map[string]string{
		"README.md":    repoFile(t, "README.md"),
		"README_en.md": repoFile(t, "README_en.md"),
		".env.example": repoFile(t, ".env.example"),
	}
	example := docs[".env.example"]
	for key, line := range map[string]string{"TRIAL_PLAN_MODE": "TRIAL_PLAN_MODE=learn", "TRIAL_PLAN_RECHECK_DAYS": "TRIAL_PLAN_RECHECK_DAYS=7"} {
		matches := regexp.MustCompile(`(?m)^`+key+`=.*$`).FindAllString(example, -1)
		if len(matches) != 1 || matches[0] != line {
			t.Errorf(".env.example 应只有一行 %s：%v", line, matches)
		}
	}
	paid, mode, days := strings.Index(example, "\nPAID_ONLY_MODELS="), strings.Index(example, "\nTRIAL_PLAN_MODE="), strings.Index(example, "\nTRIAL_PLAN_RECHECK_DAYS=")
	if paid < 0 || mode < paid || days < mode {
		t.Error(".env.example 里两项应排在 PAID_ONLY_MODELS 之后（与 configKeys、保存 .env 的顺序相同）")
	}
	for _, name := range []string{"README.md", "README_en.md"} {
		for _, row := range []string{"| `TRIAL_PLAN_MODE` | `learn` |", "| `TRIAL_PLAN_RECHECK_DAYS` | `7` |"} {
			if strings.Count(docs[name], row) != 1 {
				t.Errorf("%s 的配置表应只有一行以 %q 开头", name, row)
			}
		}
	}
	required := map[string][]string{
		"README.md": {
			"Your Google AI subscription does not include access to this model.", "与上面的权益规则是两回事", "照旧按 30 分钟、6 小时、次日零点的阶梯冷却",
			"暂按 learn 处理", "不计入连续失败上限", "每请求最多换 8 个号", "重新登录、换认证文件、管理页验证都不清", "是补充池成员",
			"被挡的模型不派给它", "`POST /api/accounts/plan-limits/clear`",
		},
		"README_en.md": {
			"Your Google AI subscription does not include access to this model.", "This is separate from the tier rules above",
			"30 minutes, 6 hours, next-midnight cool-down ladder", "treated as learn for now", "without counting toward the consecutive failure limit",
			"8-accounts-per-request limit", "signing in again, replacing the auth file and verifying in the management UI do not", "is an extra-pool member",
			"never for the models it is held off", "`POST /api/accounts/plan-limits/clear`",
		},
		".env.example": {
			"Your Google AI subscription does not include access to this model.", "与上面的权益规则是两回事", "照旧按 30 分钟、6 小时、次日零点的阶梯冷却",
			"暂按 learn 处理并记入无效项", "重新登录、换认证文件、管理页验证都不清记录", "被挡的模型不派给它",
		},
	}
	for name, fragments := range required {
		for _, fragment := range fragments {
			if !strings.Contains(docs[name], fragment) {
				t.Errorf("%s 没有写明 %q", name, fragment)
			}
		}
	}
}

// TestTrialPlanSaveQuietDefaults 保存时两项取默认值就不写（没改过时 .env 与加入它们之前逐字节相同，按默认值生效）；不是默认值的写在
// PAID_ONLY_MODELS 之后；进程环境变量照常覆盖；只改多服务器设置时保留文件里的原行
func TestTrialPlanSaveQuietDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	read := func() string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	value := Default()
	if err := value.Save(path); err != nil || strings.Contains(read(), "TRIAL_PLAN_") {
		t.Fatalf("默认值不应写：%s（%v）", read(), err)
	}
	for _, keep := range [][]string{nil, ClusterConfigKeys} {
		if err := value.SaveKeepingUnset(path, keep, nil); err != nil || strings.Contains(read(), "TRIAL_PLAN_") {
			t.Fatalf("管理页保存默认值不应写：%s（%v）", read(), err)
		}
	}
	value.TrialPlanMode = TrialPlanModeOff
	if err := value.SaveKeepingUnset(path, ClusterConfigKeys, nil); err != nil ||
		!strings.Contains(read(), "\nPAID_ONLY_MODELS=gemini-3.1-pro-preview\nTRIAL_PLAN_MODE=off\nULTRA_WARM_WORKER_LIMIT=") {
		t.Fatalf("不是默认值的一项应写在 PAID_ONLY_MODELS 之后、另一项不写：%s（%v）", read(), err)
	}
	if err := SaveClusterSettings(path, ClusterSettings{}); err != nil || !strings.Contains(read(), "\nTRIAL_PLAN_MODE=off\n") {
		t.Fatalf("只改多服务器设置时应保留原行：%s（%v）", read(), err)
	}
	loaded, err := Load(path)
	if err != nil || loaded.TrialPlanMode != TrialPlanModeOff || loaded.TrialPlanRecheckDays != DefaultTrialPlanRecheckDays {
		t.Fatalf("读回 %q、%d（%v）", loaded.TrialPlanMode, loaded.TrialPlanRecheckDays, err)
	}
	t.Setenv("TRIAL_PLAN_RECHECK_DAYS", "14")
	if loaded, err := Load(path); err != nil || loaded.TrialPlanRecheckDays != 14 || !KeyConfigured(path, "TRIAL_PLAN_MODE") {
		t.Fatalf("进程环境变量应覆盖：%d（%v）", loaded.TrialPlanRecheckDays, err)
	}
}
