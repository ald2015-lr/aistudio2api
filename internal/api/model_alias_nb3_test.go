package api

import (
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestBuildOnlyLevelModelNB3 只在 Build 通道可用、会思考的 gemini-nano-banana-3 不按思考等级处理：名字不是 gemini-<主版本> 的形式
// （主版本号为 0），不给它发 thinkingLevel；同样条件下 gemini-3 一类文本模型照旧按等级处理
func TestBuildOnlyLevelModelNB3(t *testing.T) {
	buildOnly := func(id string) aistudio.Model {
		return aistudio.Model{ID: id, Capabilities: map[string]bool{"thinking": true}, Channels: []string{string(aistudio.ChannelBuild)}}
	}
	for id, want := range map[string]bool{
		"gemini-nano-banana-3": false, "models/gemini-nano-banana-3": false, "gemini-nano-banana-3-preview": false, "gemini-3-flash-preview": true,
	} {
		if got := buildOnlyLevelModel(buildOnly(id)); got != want {
			t.Errorf("buildOnlyLevelModel(%s) = %v，期望 %v", id, got, want)
		}
	}
}
