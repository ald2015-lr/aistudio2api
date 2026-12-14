package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestValidateArgs(t *testing.T) {
	sum := sha256.Sum256([]byte("bundle"))
	sha := hex.EncodeToString(sum[:])
	controller := testControllerID(t)
	noArgs := []Verb{VerbStatus, VerbStart, VerbStop, VerbRestart, VerbEnable, VerbDisable, VerbDisk, VerbCleanCache,
		VerbRollback, VerbWriteEnv, VerbWriteNodeJSON, VerbWriteLaunchEnv, VerbReadAdminToken, VerbCheckDeps, VerbWipe}
	if len(noArgs)+2 != len(verbArgPatterns) {
		t.Fatalf("命令表有 %d 个，用例覆盖 %d 个", len(verbArgPatterns), len(noArgs)+2)
	}
	for _, verb := range noArgs {
		line, err := CommandLine(verb, nil)
		if err != nil || line != string(verb) {
			t.Fatalf("%s：%q %v", verb, line, err)
		}
		if err := ValidateArgs(verb, []string{"x"}); err == nil {
			t.Fatalf("%s 不带参数", verb)
		}
	}
	if line, err := CommandLine(VerbInstallBundle, []string{sha}); err != nil || line != "install-bundle "+sha {
		t.Fatalf("install-bundle：%q %v", line, err)
	}
	if line, err := CommandLine(VerbRevokeSelf, []string{controller}); err != nil || line != "revoke-self "+controller {
		t.Fatalf("revoke-self：%q %v", line, err)
	}
	bad := map[string]struct {
		verb Verb
		args []string
	}{
		"sha 63 位":      {VerbInstallBundle, []string{sha[:63]}},
		"sha 65 位":      {VerbInstallBundle, []string{sha + "0"}},
		"sha 大写":        {VerbInstallBundle, []string{strings.ToUpper(sha)}},
		"sha 缺":         {VerbInstallBundle, nil},
		"sha 多一个":       {VerbInstallBundle, []string{sha, sha}},
		"sha $(id)":     {VerbInstallBundle, []string{"$(id)"}},
		"c- 15 位":       {VerbRevokeSelf, []string{controller[:17]}},
		"c-;id":         {VerbRevokeSelf, []string{"c-0123;id"}},
		"revoke 换行":     {VerbRevokeSelf, []string{controller + "\nid"}},
		"status ;id":    {VerbStatus, []string{";id"}},
		"status 换行":     {VerbStatus, []string{"\n"}},
		"pull-account":  {Verb("pull-account"), nil},
		"空命令":           {Verb(""), nil},
		"status;id 当命令": {Verb("status;id"), nil},
		"status\\nid":   {Verb("status\nid"), nil},
	}
	for name, input := range bad {
		if err := ValidateArgs(input.verb, input.args); err == nil {
			t.Fatalf("%s 应被拒绝", name)
		}
		line, err := CommandLine(input.verb, input.args)
		if err == nil || line != "" {
			t.Fatalf("%s：CommandLine 应拒绝：%q", name, line)
		}
		// 错误不回显参数
		for _, arg := range input.args {
			if arg != "" && strings.Contains(err.Error(), arg) {
				t.Fatalf("%s 的错误回显了参数：%v", name, err)
			}
		}
	}
	for verb := range startFamily {
		if _, ok := verbArgPatterns[verb]; !ok {
			t.Fatalf("startFamily 里的 %s 不是分发器的命令", verb)
		}
	}
	if len(startFamily) != 7 || startFamily[VerbStatus] || startFamily[VerbInstallBundle] {
		t.Fatalf("经 start.sh 的命令：%v", startFamily)
	}
}

// testSHA 返回 data 的 sha256（十六进制，运行时计算）
func testSHA(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func TestParseCtlStatus(t *testing.T) {
	binary := testSHA("binary")
	alive := fmt.Sprintf(`{"ctl_version":1,"pid":4242,"alive":true,"starting":true,"health":false,"node_json":true,`+
		`"binary_sha256":%q,"camoufox_procs":3,"future_field":{"x":[1,2]}}`+"\n", binary)
	status, err := ParseCtlStatus([]byte(alive))
	if err != nil {
		t.Fatal(err)
	}
	if status.CtlVersion != CtlVersion || status.PID == nil || *status.PID != 4242 || !status.Alive || !status.Starting ||
		status.Health || !status.NodeJSON || status.BinarySHA256 != binary || status.CamoufoxProcs != 3 {
		t.Fatalf("解析结果 %+v", status)
	}
	stopped := `{"ctl_version":1,"pid":null,"alive":false,"starting":false,"health":false,"node_json":false,"binary_sha256":"","camoufox_procs":0}`
	status, err = ParseCtlStatus([]byte("  " + stopped + "\n\n"))
	if err != nil || status.PID != nil || status.Alive || status.BinarySHA256 != "" {
		t.Fatalf("没在跑：%+v %v", status, err)
	}
	bad := map[string]string{
		"缺 ctl_version":      `{"pid":null,"alive":false}`,
		"ctl_version 为 null": `{"ctl_version":null,"pid":null,"alive":false}`,
		"版本 2":               strings.Replace(stopped, `"ctl_version":1`, `"ctl_version":2`, 1),
		"空":                  "",
		"不是对象":               `[1]`,
		"两个对象":               stopped + stopped,
		"后面有别的":              stopped + " x",
		"sha 大写":             strings.Replace(alive, binary, strings.ToUpper(binary), 1),
		"sha 63 位":           strings.Replace(alive, binary, binary[:63], 1),
		"pid 为 0":            strings.Replace(alive, `"pid":4242`, `"pid":0`, 1),
		"pid 为负":             strings.Replace(alive, `"pid":4242`, `"pid":-1`, 1),
		"pid 为字符串":           strings.Replace(alive, `"pid":4242`, `"pid":"4242"`, 1),
		"活着却没有 pid":          strings.Replace(alive, `"pid":4242`, `"pid":null`, 1),
		"没活着却有 pid":          strings.Replace(stopped, `"pid":null`, `"pid":7`, 1),
		"进程数为负":              strings.Replace(stopped, `"camoufox_procs":0`, `"camoufox_procs":-1`, 1),
		"alive 为字符串":         strings.Replace(stopped, `"alive":false`, `"alive":"false"`, 1),
	}
	for name, out := range bad {
		if _, err := ParseCtlStatus([]byte(out)); err == nil {
			t.Fatalf("%s 应报错", name)
		} else if !errors.Is(err, ErrDispatcherOutput) || ErrorCategory(err) != "dispatcher" {
			t.Fatalf("%s 的错误应为 dispatcher 类别：%v", name, err)
		}
	}
	// 错误不回显节点给的取值
	if _, err := ParseCtlStatus([]byte(strings.Replace(alive, binary, "zz"+binary[2:], 1))); err == nil ||
		strings.Contains(err.Error(), "zz") {
		t.Fatalf("binary_sha256 的错误回显了取值：%v", err)
	}
}

func TestParseCheckDeps(t *testing.T) {
	bin, xul, fonts := testSHA("camoufox-bin"), testSHA("libxul.so"), testSHA("fc-list")
	out := fmt.Sprintf(`{"ctl_version":1,"missing":["libfoo.so","libgtk-3.so.0"],"versions_missing":["GLIBC_2.38"],`+
		`"camoufox":{"camoufox-bin":%q,"libxul.so":%q},"fonts_hash":%q,`+
		`"font_packages":["fonts-dejavu-core=2.37-2build1","fonts-liberation=1:1.07.4-11"],`+
		`"gl_packages":["libgbm1=23.2.1-1ubuntu3.1~22.04.2","mesa-vulkan-drivers=23.2.1-1ubuntu3.1~22.04.2"],`+
		`"locales":["C","C.utf8","POSIX","en_US.utf8","zh_CN.utf8"],"new_key":true}`+"\n", bin, xul, fonts)
	deps, err := ParseCheckDeps([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	want := CheckDeps{
		Missing:         []string{"libfoo.so", "libgtk-3.so.0"},
		VersionsMissing: []string{"GLIBC_2.38"},
		Camoufox:        map[string]string{"camoufox-bin": bin, "libxul.so": xul},
		FontsHash:       fonts,
		FontPackages:    []string{"fonts-dejavu-core=2.37-2build1", "fonts-liberation=1:1.07.4-11"},
		GLPackages:      []string{"libgbm1=23.2.1-1ubuntu3.1~22.04.2", "mesa-vulkan-drivers=23.2.1-1ubuntu3.1~22.04.2"},
		Locales:         []string{"C", "C.utf8", "POSIX", "en_US.utf8", "zh_CN.utf8"},
	}
	if !reflect.DeepEqual(deps, want) {
		t.Fatalf("解析结果\n%+v\n应为\n%+v", deps, want)
	}
	empty := `{"ctl_version":1,"missing":[],"versions_missing":[],"camoufox":{},"fonts_hash":"","font_packages":[],"gl_packages":[],"locales":[]}`
	if deps, err := ParseCheckDeps([]byte(empty)); err != nil || len(deps.Missing) != 0 || len(deps.Camoufox) != 0 || deps.FontsHash != "" {
		t.Fatalf("没有 Camoufox 与 fontconfig：%+v %v", deps, err)
	}
	many := make([]string, maxListEntries+1)
	for i := range many {
		many[i] = fmt.Sprintf(`"C%d"`, i)
	}
	bad := map[string]string{
		"缺 ctl_version": strings.Replace(empty, `"ctl_version":1,`, ``, 1),
		"版本 0":          strings.Replace(empty, `"ctl_version":1`, `"ctl_version":0`, 1),
		"不是 JSON":       "ok",
		"missing 带引号":   strings.Replace(empty, `"missing":[]`, `"missing":["lib\"x"]`, 1),
		"missing 带换行":   strings.Replace(empty, `"missing":[]`, `"missing":["lib\nx"]`, 1),
		"版本缺失带空格":       strings.Replace(empty, `"versions_missing":[]`, `"versions_missing":["GLIBC 2.38"]`, 1),
		"字体包没有版本":       strings.Replace(empty, `"font_packages":[]`, `"font_packages":["fonts-x"]`, 1),
		"GL 包大写":        strings.Replace(empty, `"gl_packages":[]`, `"gl_packages":["Mesa=1"]`, 1),
		"语言环境带斜杠":       strings.Replace(empty, `"locales":[]`, `"locales":["../x"]`, 1),
		"语言环境过多":        strings.Replace(empty, `"locales":[]`, `"locales":[`+strings.Join(many, ",")+`]`, 1),
		"camoufox 别的文件": strings.Replace(empty, `"camoufox":{}`, fmt.Sprintf(`"camoufox":{"evil":%q}`, bin), 1),
		"camoufox 摘要不对": strings.Replace(empty, `"camoufox":{}`, `"camoufox":{"libxul.so":"abc"}`, 1),
		"fonts_hash 不对": strings.Replace(empty, `"fonts_hash":""`, `"fonts_hash":"xyz"`, 1),
		"列表的类型不对":       strings.Replace(empty, `"missing":[]`, `"missing":"libfoo.so"`, 1),
	}
	for name, out := range bad {
		if _, err := ParseCheckDeps([]byte(out)); err == nil {
			t.Fatalf("%s 应报错", name)
		} else if !errors.Is(err, ErrDispatcherOutput) || ErrorCategory(err) != "dispatcher" {
			t.Fatalf("%s 的错误应为 dispatcher 类别：%v", name, err)
		}
	}
}
