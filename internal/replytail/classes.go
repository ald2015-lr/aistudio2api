package replytail

import "strings"

// Classes 为结尾核对开着的类别（位集，ANTI_TRUNCATION_TAIL_CHECK）
type Classes uint8

const (
	// ClassFence 为代码块没闭合
	ClassFence Classes = 1 << iota
	// ClassTag 为自定义标签没闭合或停在标签头里
	ClassTag
	// DefaultClasses 为没有配置时开着的类别
	DefaultClasses = ClassFence | ClassTag
)

// classNames 为各类别的名称，按规范写法的顺序
var classNames = []struct {
	class Classes
	name  string
}{{ClassFence, "fence"}, {ClassTag, "tag"}}

// ParseClasses 解析 ANTI_TRUNCATION_TAIL_CHECK：空为默认（fence,tag）；off 为关闭；否则为 fence、tag 的组合（不分大小写，各项去空白、
// 去重、顺序不限，空项跳过）。off 与类别同时出现、不认识的名称、只有空项时 ok 为假（无效值）
func ParseClasses(value string) (classes Classes, off, ok bool) {
	if strings.TrimSpace(value) == "" {
		return DefaultClasses, false, true
	}
	items := 0
	for item := range strings.SplitSeq(value, ",") {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		items++
		if item == "off" {
			off = true
			continue
		}
		found := false
		for _, entry := range classNames {
			if entry.name == item {
				classes |= entry.class
				found = true
			}
		}
		if !found {
			return 0, false, false
		}
	}
	if items == 0 || off && classes != 0 {
		return 0, false, false
	}
	return classes, off, true
}

// String 返回规范写法："fence,tag"、"fence"、"tag"；没有任何类别时为 "off"
func (classes Classes) String() string {
	var names []string
	for _, entry := range classNames {
		if classes&entry.class != 0 {
			names = append(names, entry.name)
		}
	}
	if len(names) == 0 {
		return "off"
	}
	return strings.Join(names, ",")
}
