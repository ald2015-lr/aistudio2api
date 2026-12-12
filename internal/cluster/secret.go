package cluster

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"unicode/utf16"
	"unicode/utf8"
)

// redactedText 为含秘密的值在 fmt（%v、%+v、%#v、%s 等）、JSON 编码与 slog 里的样子（与 internal/vault 的 [redacted] 相同）
const redactedText = "[redacted]"

// errSecretFormat 为 SecretBytes 解码失败的错误：不回显输入（输入里是密码）
var errSecretFormat = errors.New("请求格式不对")

// newSecretBuffer 返回解码用的缓冲（容量一次给够，解码中途不会换底层数组、留下没清零的副本）；只给测试替换，用来拿到缓冲检查是否清零
var newSecretBuffer = func(capacity int) []byte { return make([]byte, 0, capacity) }

// SecretBytes 为只在内存里短暂存放的秘密（装机时的 root 或 sudo 密码，C3）：只能从 JSON 字符串解码得到；用完调用 Wipe 清零。
// fmt、JSON 编码与 slog 调用得到它的方法时（值或指针本身、导出字段、切片与 map 的元素）一律显示 [redacted]。放在未导出字段里
// （含 []*SecretBytes 这类未导出字段的元素）时 fmt 与 slog 的文本格式调用不到方法、按默认格式打印，任何动词（含动词不合用时
// 回显的值）都只印出地址（见 cell）；JSON 编码与 slog 的 JSON 格式不看未导出字段。取出原文只有两个出口：SecretString（给 fleet
// 的 SSH 认证回调）与 WriteSecretLine（给 sudo 的密码行）。
// 尽力而为：Go 字符串（SecretString 里临时生成的、SSH 库内部的）与 HTTP 服务端的读缓冲无法清零（见 docs/development.md）。
// 按值复制的 SecretBytes 共用同一个缓冲：Wipe 任何一个都会清零并清空这个缓冲，另一个随之为空
type SecretBytes struct {
	// cell 指向装着秘密的切片。两层指针是有意的：fmt 按默认格式打印调用不到方法的值时，只在最外层（顶层与动词不合用时的回显）
	// 解开指向结构体、切片、数组或 map 的指针，指向指针的指针只印地址；只有一层（*[]byte 或指向含 []byte 的结构体的指针）时，
	// %s、%q、%x 等动词不合用的回显会印出字节
	cell **[]byte
}

// bytes 返回秘密的字节（没有时为 nil；对 nil 安全）
func (s *SecretBytes) bytes() []byte {
	if s == nil || s.cell == nil || *s.cell == nil {
		return nil
	}
	return **s.cell
}

// UnmarshalJSON 只接受 JSON 字符串，用自己的逐字节解码器（支持全部转义，含 \uXXXX 与代理对）解码到新的缓冲。先清零之前的值（重复的
// 键会解码两次），解码失败时清零解了一半的缓冲。null、数字、对象、单独的代理项、非法 UTF-8 与控制字符都按格式不对，错误不回显输入
func (s *SecretBytes) UnmarshalJSON(data []byte) error {
	s.Wipe()
	buffer := newSecretBuffer(len(data))
	decoded, err := decodeSecretString(data, buffer)
	if err != nil {
		ZeroBytes(buffer[:cap(buffer)])
		return err
	}
	slot := &decoded
	s.cell = &slot
	return nil
}

// decodeSecretString 把 JSON 字符串字面量 data 解码进 buffer（容量至少 len(data)，追加不会超出容量）
func decodeSecretString(data, buffer []byte) ([]byte, error) {
	if len(data) < 2 || data[0] != '"' || data[len(data)-1] != '"' {
		return buffer, errSecretFormat
	}
	body := data[1 : len(data)-1]
	for index := 0; index < len(body); {
		character := body[index]
		switch {
		case character == '"' || character < 0x20:
			return buffer, errSecretFormat
		case character == '\\':
			if index+1 >= len(body) {
				return buffer, errSecretFormat
			}
			escape := body[index+1]
			index += 2
			switch escape {
			case '"', '\\', '/':
				buffer = append(buffer, escape)
			case 'b':
				buffer = append(buffer, '\b')
			case 'f':
				buffer = append(buffer, '\f')
			case 'n':
				buffer = append(buffer, '\n')
			case 'r':
				buffer = append(buffer, '\r')
			case 't':
				buffer = append(buffer, '\t')
			case 'u':
				first, ok := hex4(body, index)
				if !ok {
					return buffer, errSecretFormat
				}
				index += 4
				value := rune(first)
				switch {
				case utf16.IsSurrogate(value) && value < 0xdc00:
					// 高代理项后面必须紧跟 \u 低代理项
					if index+6 > len(body) || body[index] != '\\' || body[index+1] != 'u' {
						return buffer, errSecretFormat
					}
					second, ok := hex4(body, index+2)
					if !ok {
						return buffer, errSecretFormat
					}
					value = utf16.DecodeRune(value, rune(second))
					if value == utf8.RuneError {
						return buffer, errSecretFormat
					}
					index += 6
				case utf16.IsSurrogate(value):
					return buffer, errSecretFormat
				}
				buffer = utf8.AppendRune(buffer, value)
			default:
				return buffer, errSecretFormat
			}
		case character < utf8.RuneSelf:
			buffer = append(buffer, character)
			index++
		default:
			value, size := utf8.DecodeRune(body[index:])
			if value == utf8.RuneError && size <= 1 {
				return buffer, errSecretFormat
			}
			buffer = append(buffer, body[index:index+size]...)
			index += size
		}
	}
	return buffer, nil
}

// hex4 读 data[index:index+4] 的四位十六进制
func hex4(data []byte, index int) (uint16, bool) {
	if index+4 > len(data) {
		return 0, false
	}
	var value uint16
	for _, character := range data[index : index+4] {
		var digit byte
		switch {
		case character >= '0' && character <= '9':
			digit = character - '0'
		case character >= 'a' && character <= 'f':
			digit = character - 'a' + 10
		case character >= 'A' && character <= 'F':
			digit = character - 'A' + 10
		default:
			return 0, false
		}
		value = value<<4 | uint16(digit)
	}
	return value, true
}

// Wipe 把秘密清零并丢掉（之后 Empty 为真，按值复制出的其他 SecretBytes 也为空）；对 nil 安全，可以重复调用
func (s *SecretBytes) Wipe() {
	if s == nil || s.cell == nil {
		return
	}
	if slot := *s.cell; slot != nil {
		ZeroBytes(*slot)
		*slot = nil
	}
	s.cell = nil
}

// Empty 判断没有秘密（没有解码过、解码出空串或已经 Wipe）；对 nil 安全
func (s *SecretBytes) Empty() bool {
	return len(s.bytes()) == 0
}

// String、GoString、Format、MarshalJSON 与 LogValue 一律输出 [redacted]：误打日志、误编码进回答也带不出秘密
func (SecretBytes) String() string                 { return redactedText }
func (SecretBytes) GoString() string               { return redactedText }
func (SecretBytes) Format(state fmt.State, _ rune) { writeRedacted(state) }
func (SecretBytes) LogValue() slog.Value           { return slog.StringValue(redactedText) }
func (SecretBytes) MarshalJSON() ([]byte, error)   { return []byte(`"` + redactedText + `"`), nil }

// writeRedacted 写出 [redacted]
func writeRedacted(state fmt.State) { _, _ = state.Write([]byte(redactedText)) }

// withString 把秘密作为字符串交给 fn（只在 fn 运行期间使用；这个字符串无法清零）
func (s *SecretBytes) withString(fn func(string) error) error {
	return fn(string(s.bytes()))
}

// writeLine 把秘密加一个换行一次写进 w（拼行用的临时缓冲写完即清零）
func (s *SecretBytes) writeLine(w io.Writer) error {
	secret := s.bytes()
	line := make([]byte, len(secret)+1)
	copy(line, secret)
	line[len(secret)] = '\n'
	_, err := w.Write(line)
	ZeroBytes(line)
	return err
}

// SecretString 把秘密作为字符串交给 fn。只给 fleet 的认证回调与 sudo 用（SSH 库的密码回调与键盘交互的回答只收字符串）
func SecretString(s *SecretBytes, fn func(string) error) error {
	return s.withString(fn)
}

// WriteSecretLine 把秘密加一个换行写进 w。只给 fleet 的认证回调与 sudo 用（sudo -S 从 stdin 读的密码行）
func WriteSecretLine(s *SecretBytes, w io.Writer) error {
	return s.writeLine(w)
}

// ZeroBytes 把 b 清零（请求正文等装过秘密的缓冲用完即清）
func ZeroBytes(b []byte) {
	clear(b)
}
