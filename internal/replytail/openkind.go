package replytail

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// open 的细分（账本 tail_kind 列，只记类别名）：只看最后一个非空行（去掉行尾空白）与它的最后一个字符，按顺序取第一条命中的规则。
// 先验（看是不是真截断，docs/anti-truncation.md 3.17）：
//   - 多为真截断：colon、comma、connector、heading、table_cut；其次 cjk_prose、ascii_func
//   - 多为良性：call（正文之后接着交出了客户端函数调用，由 Shape.NoteCall 记下）、list、cjk_short、soft_end、url、rule、table、quote
//   - 两可：digit、ascii_prose、ascii_short、other

var (
	atxHeading = regexp.MustCompile(`^ {0,3}#{1,6}(?:[ \t]+|$)`)
	hrLine     = regexp.MustCompile(`^ {0,3}(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,}|(?:_[ \t]*){3,})$`)
	listItem   = regexp.MustCompile(`^[ \t]*(?:[-*+•]|\d{1,3}[.)、]|[a-zA-Z][.)])[ \t]+\S`)
	urlTail    = regexp.MustCompile(`(?:https?://|www\.)\S+$`)
)

// asciiFunctionWords 为英文虚词：以它们结尾的英文行几乎一定是句子没写完
var asciiFunctionWords = func() map[string]bool {
	words := strings.Fields(`a an the to of and or but nor with without for in on at by from into onto about over under
is are was were be been being am do does did have has had will would can could should may might must shall
that this these those which who whom whose what when where while if than then so because as such
my your our their its his her i we you they he she it not no very more most also just only`)
	set := make(map[string]bool, len(words))
	for _, word := range words {
		set[word] = true
	}
	return set
}()

// cjkRune 判断字符是汉字、平假名、片假名或谚文
func cjkRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// openKind 返回 open 的细分（call 由调用方另判）；line 为最后一个非空行，已去掉行尾空白
func openKind(line string) string {
	trimmed := strings.TrimSpace(line)
	last, _ := utf8.DecodeLastRuneInString(trimmed)
	switch {
	case atxHeading.MatchString(line):
		return "heading"
	case hrLine.MatchString(line):
		return "rule"
	case strings.HasPrefix(trimmed, "|"):
		if last == '|' {
			return "table"
		}
		return "table_cut"
	case strings.ContainsRune(":：", last):
		return "colon"
	case strings.ContainsRune(",，、;；", last):
		return "comma"
	case strings.ContainsRune("([{（［｛「『【《〈“‘<-=+/\\&|", last):
		return "connector"
	case listItem.MatchString(line):
		return "list"
	case strings.HasPrefix(trimmed, ">"):
		return "quote"
	case urlTail.MatchString(trimmed):
		return "url"
	case unicode.IsDigit(last):
		return "digit"
	case strings.ContainsRune("～〜^＾", last):
		return "soft_end"
	case cjkRune(last):
		body := []rune(trimmed)
		if len(body) > 20 || strings.ContainsAny(string(body[:len(body)-1]), "，、；：,;") {
			return "cjk_prose"
		}
		return "cjk_short"
	case last < utf8.RuneSelf && unicode.IsLetter(last):
		words := strings.Fields(trimmed)
		lastWord := strings.ToLower(strings.TrimFunc(words[len(words)-1], func(r rune) bool { return !unicode.IsLetter(r) }))
		switch {
		case asciiFunctionWords[lastWord]:
			return "ascii_func"
		case len(words) >= 6:
			return "ascii_prose"
		}
		return "ascii_short"
	}
	return "other"
}
