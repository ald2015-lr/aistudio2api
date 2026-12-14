package fleet

import (
	"crypto/sha256"
	"encoding/hex"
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
