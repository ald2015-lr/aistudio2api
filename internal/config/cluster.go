package config

import (
	"errors"
	"slices"
	"strings"
)

// 多服务器模式（CLUSTER_MODE）的取值；空值（没有设置）按 off
const (
	ClusterModeOff        = "off"
	ClusterModeController = "controller"
	ClusterModeNode       = "node"
)

// ClusterSettings 为多服务器设置（CLUSTER_*）；C2 只有 Mode，C3、C4 逐步加字段（只能用 string、bool、int、uint、float 或切片，
// app 的 TestSameServiceConfigFields 的反射只支持这些种类）
type ClusterSettings struct {
	// Mode 为 .env 或进程环境变量里写的值（小写）；没有设置时为空，按 off（见 EffectiveMode）
	Mode string `json:"mode,omitempty"`
}

// ClusterConfigKeys 为多服务器的配置键（C3、C4 追加）：管理页保存时整体沿用文件里的原行，文件里没有就不写
// （见 app/admin.go 的 UpdateRuntimeConfig 与 Config.save）
var ClusterConfigKeys = []string{"CLUSTER_MODE"}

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

// validate 校验模式：空值（没有设置）、off、controller 或 node
func (s ClusterSettings) validate() error {
	switch s.Mode {
	case "", ClusterModeOff, ClusterModeController, ClusterModeNode:
		return nil
	}
	return errInvalidClusterMode
}

// envValues 返回写进 .env 的值；空值由 Config.save 决定写不写（沿用文件里的原行时照写，否则不写这一行）
func (s ClusterSettings) envValues() map[string]string {
	return map[string]string{"CLUSTER_MODE": s.Mode}
}

// NormalizeClusterMode 规范 CLUSTER_MODE 的写法：去掉首尾空白、改为小写；空值表示没有设置，不认识的值报错
func NormalizeClusterMode(value string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(value))
	if err := (ClusterSettings{Mode: mode}).validate(); err != nil {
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
}

// SaveClusterSettings 只改 .env 里的多服务器设置（ClusterConfigKeys；空值不写这一行），其余配置键按文件里原有的值写回：
// 不并入进程环境变量、不补写文件里没有的键、取值无效的原行照旧（与 Load 后再 Save 不同，后者会把环境变量与按默认值生效的值写进文件）。
// 与管理页保存相同，按 configKeys 的顺序整体重写：注释与程序不认识的键（如 WATCHDOG_*）会被去掉（见 .env.example）
func SaveClusterSettings(path string, settings ClusterSettings) error {
	if err := settings.validate(); err != nil {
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
