package cluster

import (
	"strings"
	"testing"
)

// TestProtoVersion 协议版本写作“主版本.次版本”，主版本相同即可对接，写法不对的一律不兼容
func TestProtoVersion(t *testing.T) {
	if got := ProtoVersion(); got != "1.0" {
		t.Fatalf("ProtoVersion() = %q", got)
	}
	for version, want := range map[string]bool{
		"1.0": true, "1.7": true, "1.12": true,
		"2.0": false, "0.9": false, "1": false, "1.": false, ".0": false, "a.b": false, "1.0.0": false,
		"+1.0": false, " 1.0": false, "1.-1": false, "": false, "99999999999999999999.0": false,
	} {
		if got := ProtoCompatible(version); got != want {
			t.Errorf("ProtoCompatible(%q) = %v，期望 %v", version, got, want)
		}
	}
}

// TestValidAccountID 账户 ID 直接用作目录名：拒绝空、过长、点开头（含 . 与 ..）、路径分隔符、NUL、控制字符与非法 UTF-8
func TestValidAccountID(t *testing.T) {
	for _, id := range []string{"a@example.com", "user+tag@example.com", "用户@example.com", "a b@example.com", strings.Repeat("a", 200)} {
		if err := ValidAccountID(id); err != nil {
			t.Errorf("ValidAccountID(%q) = %v，期望通过", id, err)
		}
	}
	for _, id := range []string{
		"", ".", "..", ".staging", "a/b", `a\b`, "a\x00b", "a\nb", "a\tb", "a\x7fb", "a\u0085b", strings.Repeat("a", 201), "\xff@example.com",
	} {
		if err := ValidAccountID(id); err == nil {
			t.Errorf("ValidAccountID(%q) 应拒绝", id)
		} else if len(id) > 3 && strings.Contains(err.Error(), id) {
			t.Errorf("错误文案不应回显 ID：%v", err)
		}
	}
}
