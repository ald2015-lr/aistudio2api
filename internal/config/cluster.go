package config

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// 多服务器模式（CLUSTER_MODE）的取值；空值（没有设置）按 off
const (
	ClusterModeOff        = "off"
	ClusterModeController = "controller"
	ClusterModeNode       = "node"
)

// ClusterSettings 为多服务器设置（CLUSTER_*）；C2 只有 Mode，C3 加主控的容量参数与浏览器优先级，C4 再加字段（只能用 string、bool、
// int、uint、float 或切片，app 的 TestSameServiceConfigFields 的反射只支持这些种类）
type ClusterSettings struct {
	// Mode 为 .env 或进程环境变量里写的值（小写）；没有设置时为空，按 off（见 EffectiveMode）
	Mode string `json:"mode,omitempty"`
	// 以下四项为主控的容量参数与浏览器优先级（C3）：保存去掉首尾空白后的原文，空为没有设置（按默认值）；取值用 …Value 方法。
	// 只用 string：TestSameServiceConfigFields 的反射只支持简单种类，原文也让只改一项的保存不改动别的项（取值无效的原行照旧）
	BrowsersPerCore string `json:"browsers_per_core,omitempty"` // CLUSTER_BROWSERS_PER_CORE：1–16 的整数，默认 3
	BrowserMemGB    string `json:"browser_mem_gb,omitempty"`    // CLUSTER_BROWSER_MEM_GB：0.2–8，默认 0.9
	MemReserveGB    string `json:"mem_reserve_gb,omitempty"`    // CLUSTER_MEM_RESERVE_GB：0–64，默认 6
	BrowserNice     string `json:"browser_nice,omitempty"`      // CLUSTER_BROWSER_NICE：0–19 的整数，默认 5
}

// ClusterConfigKeys 为多服务器的配置键（C4 追加）：管理页保存时整体沿用文件里的原行，文件里没有就不写
// （见 app/admin.go 的 UpdateRuntimeConfig 与 Config.save）；是 configKeys 的最后几项，顺序相同（.env 里的顺序）
var ClusterConfigKeys = []string{"CLUSTER_MODE", "CLUSTER_BROWSERS_PER_CORE", "CLUSTER_BROWSER_MEM_GB", "CLUSTER_MEM_RESERVE_GB", "CLUSTER_BROWSER_NICE"}

// 容量参数与浏览器优先级的默认值（没有设置或取值无效时生效）：每台节点的浏览器数上限
// C = min(核数 × 每核浏览器数, ⌊(内存GB × 0.85 − 预留GB) ÷ 每个浏览器的内存GB⌋)，节点上 Camoufox 的 nice
const (
	DefaultClusterBrowsersPerCore = 3
	DefaultClusterBrowserMemGB    = 0.9
	DefaultClusterMemReserveGB    = 6.0
	DefaultClusterBrowserNice     = 5
)

// clusterSettingRule 为一个容量键的取值范围：integer 为只收整数
type clusterSettingRule struct {
	min, max float64
	integer  bool
	// reason 为取值无效的短文案（设置接口与 Validate 的错误、进程环境变量里写错时记入无效项的原因）
	reason string
}

// clusterSettingRules 为四个容量键的取值范围
var clusterSettingRules = map[string]clusterSettingRule{
	"CLUSTER_BROWSERS_PER_CORE": {min: 1, max: 16, integer: true, reason: "CLUSTER_BROWSERS_PER_CORE 必须是 1 到 16 的整数"},
	"CLUSTER_BROWSER_MEM_GB":    {min: 0.2, max: 8, reason: "CLUSTER_BROWSER_MEM_GB 必须是 0.2 到 8 之间的数（GB）"},
	"CLUSTER_MEM_RESERVE_GB":    {min: 0, max: 64, reason: "CLUSTER_MEM_RESERVE_GB 必须是 0 到 64 之间的数（GB）"},
	"CLUSTER_BROWSER_NICE":      {min: 0, max: 19, integer: true, reason: "CLUSTER_BROWSER_NICE 必须是 0 到 19 的整数"},
}

// clusterSettingFileHint 接在 .env 里写错时记入无效项的原因后面：写明在哪里改（来自进程环境变量时只记短的文案，见 loadClusterSettings）
const clusterSettingFileHint = "（在服务器页的“多服务器设置”里改正，或改 .env）"

// errInvalidClusterMode 为 CLUSTER_MODE 取值无效（多服务器设置接口与 Validate 的错误）
var errInvalidClusterMode = errors.New("CLUSTER_MODE 必须是 off、controller 或 node")

// errInvalidClusterModeFile 为 .env 里的 CLUSTER_MODE 取值无效时记入无效项的原因：管理页顶部的无效配置提示与启动日志都显示它，
// 管理页没有这一项的控件，所以写明怎么改。取值来自进程环境变量时记短的 errInvalidClusterMode（见 loadClusterSettings）
var errInvalidClusterModeFile = errors.New("CLUSTER_MODE 必须是 off、controller 或 node（管理页不编辑这一项，保存其他设置时保留 .env 里的原行，要在 .env 里改正）")

// DefaultClusterSettings 返回多服务器设置的默认值：没有设置（按 off）
func DefaultClusterSettings() ClusterSettings {
	return ClusterSettings{}
}

// EffectiveMode 返回生效的模式：没有设置时为 off
func (s ClusterSettings) EffectiveMode() string {
	if s.Mode == "" {
		return ClusterModeOff
	}
	return s.Mode
}

// Equal 判断两份多服务器设置是否相同
func (s ClusterSettings) Equal(other ClusterSettings) bool {
	return s == other
}

// BrowsersPerCoreValue 返回生效的 CLUSTER_BROWSERS_PER_CORE：没有设置或取值无效时为默认值 3
func (s ClusterSettings) BrowsersPerCoreValue() int {
	return int(clusterSettingValue("CLUSTER_BROWSERS_PER_CORE", s.BrowsersPerCore, DefaultClusterBrowsersPerCore))
}

// BrowserMemGBValue 返回生效的 CLUSTER_BROWSER_MEM_GB：没有设置或取值无效时为默认值 0.9
func (s ClusterSettings) BrowserMemGBValue() float64 {
	return clusterSettingValue("CLUSTER_BROWSER_MEM_GB", s.BrowserMemGB, DefaultClusterBrowserMemGB)
}

// MemReserveGBValue 返回生效的 CLUSTER_MEM_RESERVE_GB：没有设置或取值无效时为默认值 6
func (s ClusterSettings) MemReserveGBValue() float64 {
	return clusterSettingValue("CLUSTER_MEM_RESERVE_GB", s.MemReserveGB, DefaultClusterMemReserveGB)
}

// BrowserNiceValue 返回生效的 CLUSTER_BROWSER_NICE：没有设置或取值无效时为默认值 5
func (s ClusterSettings) BrowserNiceValue() int {
	return int(clusterSettingValue("CLUSTER_BROWSER_NICE", s.BrowserNice, DefaultClusterBrowserNice))
}

// clusterSettingValue 返回一个容量键的生效值：value 为空或取值无效时为 fallback
func clusterSettingValue(key, value string, fallback float64) float64 {
	parsed, ok, err := parseClusterSetting(key, value)
	if err != nil || !ok {
		return fallback
	}
	return parsed
}

// settingFields 返回四个容量键与对应字段的地址（ClusterConfigKeys 里除 CLUSTER_MODE 之外的顺序）
func (s *ClusterSettings) settingFields() []clusterSettingField {
	return []clusterSettingField{
		{key: "CLUSTER_BROWSERS_PER_CORE", value: &s.BrowsersPerCore},
		{key: "CLUSTER_BROWSER_MEM_GB", value: &s.BrowserMemGB},
		{key: "CLUSTER_MEM_RESERVE_GB", value: &s.MemReserveGB},
		{key: "CLUSTER_BROWSER_NICE", value: &s.BrowserNice},
	}
}

// clusterSettingField 为一个容量键与它在 ClusterSettings 里的字段
type clusterSettingField struct {
	key   string
	value *string
}

// validateMode 校验模式：空值（没有设置）、off、controller 或 node
func (s ClusterSettings) validateMode() error {
	switch s.Mode {
	case "", ClusterModeOff, ClusterModeController, ClusterModeNode:
		return nil
	}
	return errInvalidClusterMode
}

// validateClusterSetting 校验一个容量键：空值（没有设置）或在取值范围内（Validate 逐键校验，见 configChecks）
func validateClusterSetting(key, value string) error {
	_, _, err := parseClusterSetting(key, value)
	return err
}

// envValues 返回写进 .env 的值；空值由 Config.save 决定写不写（沿用文件里的原行时照写，否则不写这一行）
func (s ClusterSettings) envValues() map[string]string {
	values := map[string]string{"CLUSTER_MODE": s.Mode}
	for _, field := range s.settingFields() {
		values[field.key] = *field.value
	}
	return values
}

// parseClusterSetting 解析一个容量键：去掉首尾空白后为空时 ok 为假（没有设置）；NaN、Inf、超出范围与整数键的小数报错
// （错误只写键与范围，不写原值）
func parseClusterSetting(key, value string) (parsed float64, ok bool, err error) {
	rule, known := clusterSettingRules[key]
	if !known {
		return 0, false, fmt.Errorf("%s 不是多服务器的容量参数", key)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false, nil
	}
	if rule.integer {
		number, err := strconv.Atoi(value)
		if err != nil || float64(number) < rule.min || float64(number) > rule.max {
			return 0, false, errors.New(rule.reason)
		}
		return float64(number), true, nil
	}
	number, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) || number < rule.min || number > rule.max {
		return 0, false, errors.New(rule.reason)
	}
	// -0（“-0”“-0.0”、JSON 的 -0）按 0：否则规范的原文会写成 “-0”
	if number == 0 {
		number = 0
	}
	return number, true, nil
}

// NormalizeClusterSetting 规范一个容量键的写法：去掉首尾空白，按键解析与校验范围，返回规范的原文（整数 strconv.Itoa，小数
// strconv.FormatFloat(v,'f',-1,64)，-0 写成 0）；空值表示没有设置。NaN、Inf、超出范围与整数键的小数都报错（错误只写键与范围，不写原值）
func NormalizeClusterSetting(key, value string) (string, error) {
	parsed, ok, err := parseClusterSetting(key, value)
	if err != nil || !ok {
		return "", err
	}
	if clusterSettingRules[key].integer {
		return strconv.Itoa(int(parsed)), nil
	}
	return strconv.FormatFloat(parsed, 'f', -1, 64), nil
}

// ReadClusterSettingsFile 只读 .env 文件里的多服务器设置（不并入进程环境变量、不校验）：Mode 去空白转小写，其余为去空白的原文
func ReadClusterSettingsFile(path string) (ClusterSettings, error) {
	values, err := readEnvFile(path)
	if err != nil {
		return ClusterSettings{}, err
	}
	settings := ClusterSettings{Mode: strings.ToLower(strings.TrimSpace(values["CLUSTER_MODE"]))}
	for _, field := range settings.settingFields() {
		*field.value = strings.TrimSpace(values[field.key])
	}
	return settings, nil
}

// NormalizeClusterMode 规范 CLUSTER_MODE 的写法：去掉首尾空白、改为小写；空值表示没有设置，不认识的值报错
func NormalizeClusterMode(value string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(value))
	if err := (ClusterSettings{Mode: mode}).validateMode(); err != nil {
		return "", err
	}
	return mode, nil
}

// loadClusterSettings 从 env 读取多服务器设置：键存在且非空时解析；写法无效时保持没有设置（按 off）并记入无效项，不阻止启动。
// 无效项的原因按取值的来源写：来自 .env 时写明管理页不编辑、要在 .env 里改正；来自进程环境变量时只写短的文案（改 .env 不起作用，
// 环境变量优先；启动日志的“来源=环境变量”与管理页提示里的“来自进程环境变量，要在启动环境里修改”已经说明怎么改）
func loadClusterSettings(loader *envLoader, target *ClusterSettings) {
	_ = loader.field("CLUSTER_MODE", true, func(value string) error {
		mode, err := NormalizeClusterMode(value)
		if err != nil {
			if loader.environment["CLUSTER_MODE"] {
				return errInvalidClusterMode
			}
			return errInvalidClusterModeFile
		}
		target.Mode = mode
		return nil
	})
	// 四个容量键：保存规范的原文；写错时保持没有设置（按默认值）并记入无效项，原因按来源写（.env 里写错时写明在哪里改）
	for _, field := range target.settingFields() {
		_ = loader.field(field.key, true, func(value string) error {
			normalized, err := NormalizeClusterSetting(field.key, value)
			if err != nil {
				if loader.environment[field.key] {
					return err
				}
				return errors.New(err.Error() + clusterSettingFileHint)
			}
			*field.value = normalized
			return nil
		})
	}
}

// SaveClusterSettings 只改 .env 里的多服务器设置（ClusterConfigKeys；空值不写这一行），其余配置键按文件里原有的值写回：
// 不并入进程环境变量、不补写文件里没有的键、取值无效的原行照旧（与 Load 后再 Save 不同，后者会把环境变量与按默认值生效的值写进文件）。
// 与管理页保存相同，按 configKeys 的顺序整体重写：注释与程序不认识的键（如 WATCHDOG_*）会被去掉（见 .env.example）。
// settings 的每个多服务器键都照写：调用方传 ReadClusterSettingsFile(path) 读出的原文、只改要改的字段，其他多服务器的行（含取值无效的）
// 原样留着。只校验 Mode（四个容量键按原文写，不校验）
func SaveClusterSettings(path string, settings ClusterSettings) error {
	if err := settings.validateMode(); err != nil {
		return err
	}
	existing, err := readEnvFile(path)
	if err != nil {
		return err
	}
	cluster := settings.envValues()
	values := make(map[string]string, len(configKeys))
	omitted := make(map[string]struct{})
	for _, key := range configKeys {
		if slices.Contains(ClusterConfigKeys, key) {
			values[key] = cluster[key]
			if values[key] == "" {
				omitted[key] = struct{}{}
			}
			continue
		}
		value, ok := existing[key]
		if !ok {
			omitted[key] = struct{}{}
			continue
		}
		values[key] = value
	}
	return atomicWrite(path, renderEnv(configKeys[:], values, omitted), 0o600)
}
