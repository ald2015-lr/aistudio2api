package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// secretHolder 为装着秘密的请求体（与 C3 的添加节点请求相同，秘密在导出字段里）
type secretHolder struct {
	User     string      `json:"user"`
	Password SecretBytes `json:"password"`
}

// captureSecretBuffers 换掉 newSecretBuffer，返回此后每次解码分配的缓冲（测试结束时还原）
func captureSecretBuffers(t *testing.T) *[][]byte {
	t.Helper()
	var buffers [][]byte
	original := newSecretBuffer
	newSecretBuffer = func(capacity int) []byte {
		buffer := original(capacity)
		buffers = append(buffers, buffer)
		return buffer
	}
	t.Cleanup(func() { newSecretBuffer = original })
	return &buffers
}

// allZero 判断 buffer 的整个容量都是 0
func allZero(buffer []byte) bool {
	for _, value := range buffer[:cap(buffer)] {
		if value != 0 {
			return false
		}
	}
	return true
}

// TestSecretBytesUnmarshal 自己的解码器与 encoding/json 解出的字符串相同（普通字符、各种转义、\uXXXX、代理对、非 ASCII）；
// 单独的代理项、非字符串、控制字符、非法 UTF-8、截断的转义都报“请求格式不对”，错误不回显输入
func TestSecretBytesUnmarshal(t *testing.T) {
	for _, literal := range []string{
		`"plain-Pass_123"`, `"a\"b"`, `"a\\b"`, `"a\/b"`, `"\b\f\n\r\t"`, `"é"`, `"é"`, `"éx"`, `"😀"`, `"😀"`,
		`"😀z"`, `""`, `"sentinel PW;$(x)'\"\\é<&>%"`, `"\u0000"`, `"<&>"`, "\"\x7f\"",
	} {
		var secret SecretBytes
		if err := secret.UnmarshalJSON([]byte(literal)); err != nil {
			t.Fatalf("解码 %s 失败：%v", literal, err)
		}
		var want string
		if err := json.Unmarshal([]byte(literal), &want); err != nil {
			t.Fatal(err)
		}
		if string(secret.bytes()) != want {
			t.Fatalf("解码 %s = %q，期望 %q", literal, secret.bytes(), want)
		}
		var holder secretHolder
		if err := json.Unmarshal([]byte(`{"user":"root","password":`+literal+`}`), &holder); err != nil || string(holder.Password.bytes()) != want {
			t.Fatalf("经 json.Unmarshal 解码 %s = %q err=%v", literal, holder.Password.bytes(), err)
		}
		if secret.Empty() != (want == "") {
			t.Fatalf("Empty() = %t，秘密 %q", secret.Empty(), want)
		}
	}
	for _, literal := range []string{
		`"\ud83d"`, `"\ude00"`, `"\ud83dA"`, `"\ud83dx"`, `"\ud83d\ud83d"`, `12345678`, `null`, `true`, `{"a":"bcdefgh"}`, `["abcdefgh"]`,
		`"abc`, `abc"`, `"`, ``, `"abc\"`, `"ab\x"`, `"ab\u12"`, `"ab\u12zz"`, "\"ab\ncd\"", "\"ab\tcd\"", "\"ab\xffcd\"", `"ab"cd"`,
	} {
		var secret SecretBytes
		err := secret.UnmarshalJSON([]byte(literal))
		if err == nil || err.Error() != "请求格式不对" {
			t.Fatalf("解码 %q 应报格式不对：%v", literal, err)
		}
		if !secret.Empty() {
			t.Fatalf("解码失败之后不应留下秘密：%q", literal)
		}
	}
	// 经 json.Unmarshal 的错误也不回显输入
	var holder secretHolder
	err := json.Unmarshal([]byte(`{"password":"secret-\ud83d-value"}`), &holder)
	if err == nil || strings.Contains(err.Error(), "secret-") {
		t.Fatalf("单独的代理项应报错且不回显：%v", err)
	}
	if err := json.Unmarshal([]byte(`{"password":1234567890}`), &holder); err == nil || strings.Contains(err.Error(), "1234567890") {
		t.Fatalf("数字应报错且不回显：%v", err)
	}
}

// TestSecretBytesNeverPrinted 秘密在 fmt 的各种写法、放在结构体里、JSON 编码与 slog（文本与 JSON）里一律是 [redacted]
func TestSecretBytesNeverPrinted(t *testing.T) {
	var holder secretHolder
	if err := json.Unmarshal([]byte(`{"user":"root","password":"never-print-me-7"}`), &holder); err != nil {
		t.Fatal(err)
	}
	secret := holder.Password
	var texts []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
		texts = append(texts, fmt.Sprintf(verb, secret), fmt.Sprintf(verb, &secret), fmt.Sprintf(verb, holder), fmt.Sprintf(verb, &holder))
	}
	texts = append(texts, fmt.Sprint(secret), fmt.Sprintln(&secret, holder), secret.String(), secret.GoString(),
		fmt.Errorf("包装：%v", holder).Error())
	data, err := json.Marshal(holder)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"user":"root","password":"[redacted]"}` {
		t.Fatalf("JSON 编码 = %s", data)
	}
	texts = append(texts, string(data))
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("请求", "secret", secret, "pointer", &secret, "holder", holder)
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("请求", "secret", secret, "pointer", &secret, "holder", holder)
	texts = append(texts, logs.String())
	for _, text := range texts {
		if strings.Contains(text, "never-print-me") || strings.Contains(text, "6e657665") || !strings.Contains(text, "[redacted]") {
			t.Fatalf("输出应只有 [redacted]：%s", text)
		}
	}
}

// unexportedSecretHolder 把秘密放在未导出字段里（装机的运行状态之类的结构体）：fmt 与 slog 的文本格式拿不到它的方法
type unexportedSecretHolder struct {
	name     string
	password SecretBytes
	pointer  *SecretBytes
	list     []*SecretBytes
	values   []SecretBytes
	nested   secretHolder
	redactor *Redactor
}

// TestSecretBytesUnexportedFieldNeverPrinted 秘密在未导出字段里（值、指针、切片的元素、未导出字段里的导出字段、Redactor 登记的
// 引用）时，fmt 的各种动词（含不合用的动词的回显）、Sprint、Sprintln、Errorf 与 slog 的文本和 JSON 格式都只印出地址或
// [redacted]，不出现原文、十六进制或逐字节的十进制
func TestSecretBytesUnexportedFieldNeverPrinted(t *testing.T) {
	const plain = "never-print-me-8"
	var secret SecretBytes
	if err := secret.UnmarshalJSON([]byte(`"` + plain + `"`)); err != nil {
		t.Fatal(err)
	}
	var redactor Redactor
	redactor.AddSecret(&secret)
	holder := unexportedSecretHolder{name: "root", password: secret, pointer: &secret, list: []*SecretBytes{&secret},
		values: []SecretBytes{secret}, nested: secretHolder{User: "root", Password: secret}, redactor: &redactor}
	var texts []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%p", "%t"} {
		texts = append(texts, fmt.Sprintf(verb, holder), fmt.Sprintf(verb, &holder), fmt.Sprintf(verb, &redactor),
			fmt.Sprintf(verb, redactor.secrets))
	}
	texts = append(texts, fmt.Sprint(holder), fmt.Sprintln(&holder), fmt.Errorf("包装：%v", holder).Error())
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("运行", "holder", holder, "pointer", &holder, "redactor", &redactor)
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("运行", "holder", holder, "pointer", &holder, "redactor", &redactor)
	texts = append(texts, logs.String())
	var decimal []string
	for _, value := range []byte(plain[:6]) {
		decimal = append(decimal, fmt.Sprint(value))
	}
	leaks := []string{plain[:10], fmt.Sprintf("%x", plain[:6]), fmt.Sprintf("%X", plain[:6]), strings.Join(decimal, " "),
		strings.Join(decimal, ","), fmt.Sprintf("%#x, %#x", plain[0], plain[1])}
	for _, text := range texts {
		for _, leak := range leaks {
			if strings.Contains(text, leak) {
				t.Fatalf("输出里有秘密（%q）：%s", leak, text)
			}
		}
	}
	// 秘密仍在、照常打码：上面只是打印不出来
	if got := redactor.RedactString("pw " + plain); got != "pw [已打码]" {
		t.Fatalf("打码 = %q", got)
	}
}

// TestSecretBytesWipe Wipe 把底层数组清零并丢掉秘密；可以重复调用，对 nil 安全；两个出口拿到的是原文
func TestSecretBytesWipe(t *testing.T) {
	var secret SecretBytes
	if err := secret.UnmarshalJSON([]byte(`"wipe-me-please"`)); err != nil {
		t.Fatal(err)
	}
	var seen string
	if err := SecretString(&secret, func(text string) error { seen = text; return nil }); err != nil || seen != "wipe-me-please" {
		t.Fatalf("SecretString = %q err=%v", seen, err)
	}
	stop := errors.New("停")
	if err := SecretString(&secret, func(string) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("SecretString 应返回 fn 的错误：%v", err)
	}
	var line bytes.Buffer
	if err := WriteSecretLine(&secret, &line); err != nil || line.String() != "wipe-me-please\n" {
		t.Fatalf("WriteSecretLine = %q err=%v", line.String(), err)
	}
	backing := secret.bytes()
	copied := secret
	secret.Wipe()
	if !allZero(backing) || secret.bytes() != nil || !secret.Empty() {
		t.Fatalf("Wipe 之后底层数组 = %q", backing)
	}
	// 按值复制出的 SecretBytes 共用同一个缓冲：一个 Wipe 之后另一个也为空，拿不到清零之前的原文
	if !copied.Empty() || copied.bytes() != nil {
		t.Fatalf("复制品在 Wipe 之后应为空：%q", copied.bytes())
	}
	secret.Wipe()
	var none *SecretBytes
	none.Wipe()
	if !none.Empty() {
		t.Fatal("nil 应为空")
	}
	line.Reset()
	if err := WriteSecretLine(&secret, &line); err != nil || line.String() != "\n" {
		t.Fatalf("Wipe 之后 WriteSecretLine = %q err=%v", line.String(), err)
	}
}

// TestZeroBytes ZeroBytes 把切片清零（nil 与空切片安全）
func TestZeroBytes(t *testing.T) {
	buffer := []byte(`{"password":"abc"}`)
	ZeroBytes(buffer)
	if !bytes.Equal(buffer, make([]byte, len(buffer))) {
		t.Fatalf("清零之后 = %q", buffer)
	}
	ZeroBytes(nil)
	ZeroBytes([]byte{})
}

// TestSecretBytesDuplicateKey 重复的 password 键解码两次：第一次的底层数组在第二次解码时清零，留下的是后一个
func TestSecretBytesDuplicateKey(t *testing.T) {
	buffers := captureSecretBuffers(t)
	var holder secretHolder
	if err := json.Unmarshal([]byte(`{"password":"first-secret","password":"second"}`), &holder); err != nil {
		t.Fatal(err)
	}
	if len(*buffers) != 2 {
		t.Fatalf("应解码两次：%d", len(*buffers))
	}
	if !allZero((*buffers)[0]) {
		t.Fatalf("第一次的底层数组应已清零：%q", (*buffers)[0][:cap((*buffers)[0])])
	}
	if string(holder.Password.bytes()) != "second" {
		t.Fatalf("留下的秘密 = %q", holder.Password.bytes())
	}
	holder.Password.Wipe()
	if !allZero((*buffers)[1]) {
		t.Fatal("Wipe 之后第二次的底层数组应已清零")
	}
}

// TestSecretBytesWipeOnError 解码失败（截断的转义、解了一半之后的非法字符）时清零解了一半的缓冲，之前的值也已清零
func TestSecretBytesWipeOnError(t *testing.T) {
	buffers := captureSecretBuffers(t)
	var secret SecretBytes
	if err := secret.UnmarshalJSON([]byte(`"previous-value"`)); err != nil {
		t.Fatal(err)
	}
	for _, literal := range []string{`"partial-secret\u12"`, `"partial-secret\`, "\"partial-secret\x01\"", `"partial-secret\ud83d"`} {
		if err := secret.UnmarshalJSON([]byte(literal)); err == nil {
			t.Fatalf("解码 %q 应失败", literal)
		}
	}
	if len(*buffers) != 5 {
		t.Fatalf("应分配 5 个缓冲：%d", len(*buffers))
	}
	for index, buffer := range *buffers {
		if !allZero(buffer) {
			t.Fatalf("第 %d 个缓冲没有清零：%q", index+1, buffer[:cap(buffer)])
		}
	}
	if !secret.Empty() {
		t.Fatal("失败之后不应留下秘密")
	}
}
