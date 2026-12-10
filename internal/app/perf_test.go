package app

import "testing"

// TestPerformanceStatsTokenCache GET /api/debug/perf 的统计带本地分词缓存一项 token_cache（只看有没有，取值见 aistudio 的测试）
func TestPerformanceStatsTokenCache(t *testing.T) {
	stats, ok := (&runtimeManager{}).PerformanceStats().(map[string]any)
	if !ok {
		t.Fatalf("PerformanceStats 应返回 map，得到 %T", (&runtimeManager{}).PerformanceStats())
	}
	cache, ok := stats["token_cache"].(map[string]any)
	if !ok || cache["limit"] == nil {
		t.Fatalf("应带 token_cache: %v", stats["token_cache"])
	}
}
