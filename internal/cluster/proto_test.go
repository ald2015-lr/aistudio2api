package cluster

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// testClaim 返回一份有效的认领
func testClaim() Claim {
	nice := 10
	return Claim{
		ControllerID: "c-0123456789abcdef", ClusterProto: ProtoVersion(), AssignVersion: 3,
		Accounts:   []ClaimAccount{{ID: "a@example.com", Epoch: 1}, {ID: "b@example.com", Epoch: 4}},
		OwnedPorts: []int{10023, 10001}, SparePorts: []int{10050, 10001}, BrowserNice: &nice, SettingsDigest: "sha256:settings",
	}
}

// TestClaimValidate 认领的校验：分配版本、账户（数量、ID、epoch、重复）、端口（范围，两端的 1 与 65535 有效；各自重复）与 nice 值；
// 错误只回显账户 ID 与端口
func TestClaimValidate(t *testing.T) {
	valid := testClaim()
	if err := valid.Validate(); err != nil {
		t.Fatalf("有效的认领校验失败：%v", err)
	}
	empty := Claim{AssignVersion: 1}
	if err := empty.Validate(); err != nil {
		t.Fatalf("没有账户与端口的认领应有效：%v", err)
	}
	tooMany := Claim{AssignVersion: 1, Accounts: make([]ClaimAccount, 0, 100001)}
	for index := range 100000 {
		tooMany.Accounts = append(tooMany.Accounts, ClaimAccount{ID: fmt.Sprintf("u%d@example.com", index), Epoch: 1})
	}
	if err := tooMany.Validate(); err != nil {
		t.Fatalf("100000 个账户应有效：%v", err)
	}
	tooMany.Accounts = append(tooMany.Accounts, ClaimAccount{ID: "u100000@example.com", Epoch: 1})
	for _, nice := range []int{-20, 0, 19} {
		claim := testClaim()
		claim.BrowserNice = &nice
		if err := claim.Validate(); err != nil {
			t.Fatalf("browser_nice=%d 应有效：%v", nice, err)
		}
	}
	edges := testClaim()
	edges.OwnedPorts, edges.SparePorts = []int{1, 65535}, []int{65535, 1}
	if err := edges.Validate(); err != nil {
		t.Fatalf("端口 1 与 65535 在范围之内，应有效：%v", err)
	}
	if ports := edges.Ports(); !slices.Equal(ports, []int{1, 65535}) {
		t.Fatalf("Ports = %v", ports)
	}

	for _, test := range []struct {
		name    string
		claim   Claim
		want    string
		noValue string
	}{
		{name: "分配版本 0", claim: func() Claim { claim := testClaim(); claim.AssignVersion = 0; return claim }(), want: "assign_version"},
		{name: "账户超过上限", claim: tooMany, want: "100000"},
		{name: "账户 ID 为空", claim: withAccounts(ClaimAccount{ID: "", Epoch: 1}), want: "账户 ID 为空"},
		{name: "账户 ID 带斜杠", claim: withAccounts(ClaimAccount{ID: "../x@example.com", Epoch: 1}), want: "第 1 个账户", noValue: "../x"},
		{name: "epoch 0", claim: withAccounts(ClaimAccount{ID: "a@example.com", Epoch: 0}), want: "a@example.com 的 epoch"},
		{name: "账户重复", claim: withAccounts(ClaimAccount{ID: "a@example.com", Epoch: 1}, ClaimAccount{ID: "a@example.com", Epoch: 2}),
			want: "a@example.com 重复"},
		{name: "已分配端口 0", claim: func() Claim { claim := testClaim(); claim.OwnedPorts = []int{0}; return claim }(), want: "owned_ports"},
		{name: "备用端口 65536", claim: func() Claim { claim := testClaim(); claim.SparePorts = []int{65536}; return claim }(),
			want: "spare_ports 有不在 1 到 65535 的端口 65536"},
		{name: "负端口", claim: func() Claim { claim := testClaim(); claim.OwnedPorts = []int{-1}; return claim }(), want: "owned_ports"},
		{name: "已分配端口重复", claim: func() Claim { claim := testClaim(); claim.OwnedPorts = []int{10001, 10001}; return claim }(),
			want: "owned_ports 端口 10001 重复"},
		{name: "备用端口重复", claim: func() Claim { claim := testClaim(); claim.SparePorts = []int{10050, 10050}; return claim }(),
			want: "spare_ports 端口 10050 重复"},
		{name: "nice 20", claim: func() Claim { claim := testClaim(); nice := 20; claim.BrowserNice = &nice; return claim }(),
			want: "browser_nice 必须在 -20 到 19"},
		{name: "nice -21", claim: func() Claim { claim := testClaim(); nice := -21; claim.BrowserNice = &nice; return claim }(),
			want: "browser_nice", noValue: "-21"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := test.claim.Validate()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("应校验失败并写明 %q：%v", test.want, err)
			}
			if test.noValue != "" && strings.Contains(err.Error(), test.noValue) {
				t.Fatalf("错误文案不应回显 %q：%v", test.noValue, err)
			}
			if strings.Contains(err.Error(), test.claim.ControllerID) && test.claim.ControllerID != "" {
				t.Fatalf("错误文案不应回显主控 ID：%v", err)
			}
		})
	}
}

// withAccounts 返回只换了账户列表的有效认领
func withAccounts(accounts ...ClaimAccount) Claim {
	claim := testClaim()
	claim.Accounts = accounts
	return claim
}

// TestClaimAssignedAndPorts 分配的账户 → epoch；端口为已分配与备用的并集（升序、不重复，没有端口时为空切片）
func TestClaimAssignedAndPorts(t *testing.T) {
	claim := testClaim()
	assigned := claim.Assigned()
	if len(assigned) != 2 || assigned["a@example.com"] != 1 || assigned["b@example.com"] != 4 {
		t.Fatalf("Assigned = %v", assigned)
	}
	if ports := claim.Ports(); !slices.Equal(ports, []int{10001, 10023, 10050}) {
		t.Fatalf("Ports = %v", ports)
	}
	if !slices.Equal(claim.OwnedPorts, []int{10023, 10001}) {
		t.Fatalf("Ports 不应改动认领里的列表：%v", claim.OwnedPorts)
	}
	empty := Claim{AssignVersion: 1}
	if ports := empty.Ports(); ports == nil || len(ports) != 0 {
		t.Fatalf("没有端口时应为空切片：%#v", ports)
	}
	if assigned := empty.Assigned(); assigned == nil || len(assigned) != 0 {
		t.Fatalf("没有账户时应为空表：%#v", assigned)
	}
	digest := AssignmentDigest(claim.Assigned(), claim.Ports())
	if !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("分配摘要 = %q", digest)
	}
}

// TestClaimJSONFieldNames 认领的 JSON 字段名与内部接口约定（docs/cluster-plan.md 附录 A）一致；没有内容的列表写成 []，
// browser_nice 与 settings_digest 没有设置时不写；读回相同
func TestClaimJSONFieldNames(t *testing.T) {
	claim := testClaim()
	data, err := json.Marshal(claim)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	want := []string{"accounts", "assign_version", "browser_nice", "cluster_proto", "controller_id", "owned_ports", "settings_digest", "spare_ports"}
	if !slices.Equal(keys, want) {
		t.Fatalf("认领的字段 = %v，期望 %v", keys, want)
	}
	var accounts []map[string]json.RawMessage
	if err := json.Unmarshal(fields["accounts"], &accounts); err != nil || len(accounts) != 2 {
		t.Fatalf("accounts = %s err=%v", fields["accounts"], err)
	}
	if string(accounts[0]["id"]) != `"a@example.com"` || string(accounts[0]["epoch"]) != "1" || len(accounts[0]) != 2 {
		t.Fatalf("账户的字段 = %s", fields["accounts"])
	}
	var decoded Claim
	if err := json.Unmarshal(data, &decoded); err != nil || decoded.AssignVersion != 3 || decoded.BrowserNice == nil ||
		*decoded.BrowserNice != 10 || !slices.Equal(decoded.Accounts, claim.Accounts) || !slices.Equal(decoded.SparePorts, claim.SparePorts) {
		t.Fatalf("读回 = %+v err=%v", decoded, err)
	}

	bare, err := json.Marshal(Claim{AssignVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"controller_id":"","cluster_proto":"","assign_version":1,"accounts":[],"owned_ports":[],"spare_ports":[]}`; string(bare) != want {
		t.Fatalf("空认领 = %s，期望 %s", bare, want)
	}
}

// TestClaimResultEmptyLists 认领的回答：每个列表没有内容时都写成 [] 而不是 null；字段名与读回
func TestClaimResultEmptyLists(t *testing.T) {
	data, err := json.Marshal(ClaimResult{NodeID: "n-0a1b", State: NodeStateClaimed, AssignVersion: 2, AssignDigest: "sha256:digest"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"node_id":"n-0a1b","state":"claimed","assign_version":2,"assign_digest":"sha256:digest","kept":[],"staled":[],` +
		`"ahead":[],"missing":[],"recovered":[],"discarded":[],"unowned":[],"staged":[]}`
	if string(data) != want {
		t.Fatalf("空回答 = %s\n期望 %s", data, want)
	}
	// 指针与值编码相同
	pointer, err := json.Marshal(&ClaimResult{NodeID: "n-0a1b", State: NodeStateClaimed, AssignVersion: 2, AssignDigest: "sha256:digest"})
	if err != nil || string(pointer) != want {
		t.Fatalf("指针编码 = %s err=%v", pointer, err)
	}

	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	full := ClaimResult{
		NodeID: "n-0a1b", State: NodeStateClaimed, AssignVersion: 2, AssignDigest: "sha256:digest",
		Kept: []string{"a@example.com"}, Staled: []EpochRef{{ID: "b@example.com", LocalEpoch: 3}},
		Ahead: []EpochRef{{ID: "c@example.com", LocalEpoch: 9}}, Missing: []string{"d@example.com"},
		Recovered: []string{"e@example.com"}, Discarded: []string{"f@example.com"},
		Unowned: []EpochRef{{ID: "g@example.com", LocalEpoch: 1}}, Staged: []StagedRef{{ID: "h@example.com", At: at}},
	}
	data, err = json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"staled":[{"id":"b@example.com","local_epoch":3}]`, `"staged":[{"id":"h@example.com","at":"2026-03-04T05:06:07Z"}]`} {
		if !strings.Contains(string(data), fragment) {
			t.Fatalf("回答应含 %s：%s", fragment, data)
		}
	}
	var decoded ClaimResult
	if err := json.Unmarshal(data, &decoded); err != nil || !slices.Equal(decoded.Ahead, full.Ahead) ||
		!slices.Equal(decoded.Missing, full.Missing) || len(decoded.Staged) != 1 || !decoded.Staged[0].At.Equal(at) {
		t.Fatalf("读回 = %+v err=%v", decoded, err)
	}
}

// TestNodeStatusJSON 节点状态的字段名；惰性原因只在惰性时写；列表写成 []、端口计数写成 {}（键为十进制端口号）
func TestNodeStatusJSON(t *testing.T) {
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	status := NodeStatus{
		NodeID: "n-0a1b", ClusterProto: ProtoVersion(), Version: NodeVersion{SHA256: "exe-digest", Revision: "abc1234", Modified: true},
		State: NodeStateInert, InertReason: "unclaimed", Service: "STOPPED", Time: now, BootMS: 1500,
	}
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"node_id":"n-0a1b","cluster_proto":"1.0","version":{"sha256":"exe-digest","revision":"abc1234","modified":true},` +
		`"state":"inert","inert_reason":"unclaimed","service":"STOPPED","assign_version":0,"assign_digest":"",` +
		`"ports":{"owned":[],"releasing":[],"counts":{}},"staged":[],"time":"2026-03-04T05:06:07Z","boot_ms":1500}`
	if string(data) != want {
		t.Fatalf("惰性节点状态 = %s\n期望 %s", data, want)
	}

	status.State, status.InertReason, status.Service, status.AssignVersion = NodeStateClaimed, "", "RUNNING", 5
	status.AssignDigest = "sha256:digest"
	status.Ports = NodePorts{Owned: []int{10001, 10002}, Releasing: []int{10003}, Counts: map[string]int{"10001": 4, "10002": 0}}
	status.Staged = []StagedRef{{ID: "a@example.com", At: now}}
	data, err = json.Marshal(&status)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "inert_reason") {
		t.Fatalf("已认领时不写惰性原因：%s", data)
	}
	if !strings.Contains(string(data), `"ports":{"owned":[10001,10002],"releasing":[10003],"counts":{"10001":4,"10002":0}}`) {
		t.Fatalf("端口 = %s", data)
	}
	var decoded NodeStatus
	if err := json.Unmarshal(data, &decoded); err != nil || decoded.Ports.Counts["10001"] != 4 || decoded.AssignVersion != 5 ||
		!decoded.Time.Equal(now) || decoded.Version != status.Version || len(decoded.Staged) != 1 {
		t.Fatalf("读回 = %+v err=%v", decoded, err)
	}

	request, err := json.Marshal(StatusRequest{})
	if err != nil || string(request) != `{}` {
		t.Fatalf("空的 status 请求 = %s err=%v", request, err)
	}
	request, err = json.Marshal(StatusRequest{ControllerID: "c-0123456789abcdef", ClusterProto: "1.0"})
	if err != nil || string(request) != `{"controller_id":"c-0123456789abcdef","cluster_proto":"1.0"}` {
		t.Fatalf("status 请求 = %s err=%v", request, err)
	}
}

// c2StatusJSON 为 TestNodeStatusJSON 里惰性节点状态的 C2 编码（C3 的字段都没有值时与它逐字节相同）
const c2StatusJSON = `{"node_id":"n-0a1b","cluster_proto":"1.0","version":{"sha256":"exe-digest","revision":"abc1234","modified":true},` +
	`"state":"inert","inert_reason":"unclaimed","service":"STOPPED","assign_version":0,"assign_digest":"",` +
	`"ports":{"owned":[],"releasing":[],"counts":{}},"staged":[],"time":"2026-03-04T05:06:07Z","boot_ms":1500}`

// c2Status 返回 TestNodeStatusJSON 里的惰性节点状态
func c2Status() NodeStatus {
	return NodeStatus{
		NodeID: "n-0a1b", ClusterProto: ProtoVersion(), Version: NodeVersion{SHA256: "exe-digest", Revision: "abc1234", Modified: true},
		State: NodeStateInert, InertReason: "unclaimed", Service: "STOPPED", Time: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC), BootMS: 1500,
	}
}

// TestNodeStatusC3FieldsOmitted C3 的字段（host、accounts、workers、inflight、browser_nice、listen_loopback、端口变化与序号）没有值时
// 都不写：编码与 C2 逐字节相同（空的端口变化列表也不写）
func TestNodeStatusC3FieldsOmitted(t *testing.T) {
	status := c2Status()
	data, err := json.Marshal(status)
	if err != nil || string(data) != c2StatusJSON {
		t.Fatalf("C3 字段都没有值时 = %s err=%v\n期望 %s", data, err, c2StatusJSON)
	}
	status.Ports.ExcludedNew, status.Ports.AutoMoves = []PortExcluded{}, []PortAutoMove{}
	data, err = json.Marshal(&status)
	if err != nil || string(data) != c2StatusJSON {
		t.Fatalf("空的端口变化列表也不写：%s err=%v", data, err)
	}
	for _, request := range []StatusRequest{{}, {AckSeq: 0}} {
		if data, err := json.Marshal(request); err != nil || string(data) != `{}` {
			t.Fatalf("ack_seq 为 0 时不写：%s err=%v", data, err)
		}
	}
	if data, err := json.Marshal(NodeSettingsResult{Applied: true}); err != nil || string(data) != `{"applied":true}` {
		t.Fatalf("没有 browser_nice 的 node-settings 回答 = %s err=%v", data, err)
	}
}

// TestNodeStatusC3JSON C3 的每个字段都有值时的编码（字段名与 docs/cluster-plan.md 附录 A 一致）与读回
func TestNodeStatusC3JSON(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 8, 0, time.UTC)
	busy, inflight, nice, loopback := 0.25, 3, 7, true
	status := c2Status()
	status.Host = &HostStats{CPUs: 16, Load1: 3.5, CPUBusy: &busy, MemTotalMB: 64000, MemAvailMB: 20000, DiskFreeMB: 80000, CamoufoxProcs: 2}
	status.Accounts = &AccountCounts{Total: 3, Ready: 2, Pro: 1, Ultra: 1}
	status.Workers = &WorkerCounts{Warm: 4, Busy: 1, Limit: 44}
	status.Inflight, status.BrowserNice, status.ListenLoopback = &inflight, &nice, &loopback
	status.Ports.ReportSeq = 2
	status.Ports.ExcludedNew = []PortExcluded{{Seq: 1, Port: 10031, At: at, Auto: true}}
	status.Ports.AutoMoves = []PortAutoMove{{Seq: 2, Account: "a@example.com", From: 10031, To: 10040, At: at}}
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"node_id":"n-0a1b","cluster_proto":"1.0","version":{"sha256":"exe-digest","revision":"abc1234","modified":true},` +
		`"state":"inert","inert_reason":"unclaimed","service":"STOPPED","assign_version":0,"assign_digest":"",` +
		`"ports":{"owned":[],"releasing":[],"counts":{},"report_seq":2,` +
		`"excluded_new":[{"seq":1,"port":10031,"at":"2026-03-04T05:06:08Z","auto":true}],` +
		`"auto_moves":[{"seq":2,"account":"a@example.com","from":10031,"to":10040,"at":"2026-03-04T05:06:08Z"}]},` +
		`"staged":[],"time":"2026-03-04T05:06:07Z","boot_ms":1500,` +
		`"host":{"cpus":16,"load1":3.5,"cpu_busy":0.25,"mem_total_mb":64000,"mem_avail_mb":20000,"disk_free_mb":80000,"camoufox_procs":2},` +
		`"accounts":{"total":3,"ready":2,"pro":1,"ultra":1},"workers":{"warm":4,"busy":1,"limit":44},"inflight":3,` +
		`"browser_nice":7,"listen_loopback":true}`
	if string(data) != want {
		t.Fatalf("C3 节点状态 = %s\n期望 %s", data, want)
	}
	var decoded NodeStatus
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Host == nil || *decoded.Host.CPUBusy != busy || decoded.Host.CamoufoxProcs != 2 || *decoded.Accounts != *status.Accounts ||
		*decoded.Workers != *status.Workers || *decoded.Inflight != 3 || *decoded.BrowserNice != 7 || !*decoded.ListenLoopback ||
		decoded.Ports.ReportSeq != 2 || !slices.Equal(decoded.Ports.AutoMoves, status.Ports.AutoMoves) || len(decoded.Ports.ExcludedNew) != 1 ||
		!decoded.Ports.ExcludedNew[0].Auto {
		t.Fatalf("读回 = %+v", decoded)
	}
	// 0 与假也照写（指针字段有值时）；第一次采样没有 cpu_busy
	zero, off := 0, false
	status = c2Status()
	status.Host = &HostStats{CPUs: 1}
	status.Inflight, status.BrowserNice, status.ListenLoopback = &zero, &zero, &off
	data, err = json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"host":{"cpus":1,"load1":0,"mem_total_mb":0`, `"inflight":0`, `"browser_nice":0`, `"listen_loopback":false`} {
		if !strings.Contains(string(data), fragment) {
			t.Fatalf("应含 %s：%s", fragment, data)
		}
	}
	if strings.Contains(string(data), "cpu_busy") {
		t.Fatalf("没有上一次采样时不写 cpu_busy：%s", data)
	}
}

// TestStatusRequestAckSeq status 请求的 ack_seq：大于 0 时写出、读回；0 时不写（与 C2 相同）
func TestStatusRequestAckSeq(t *testing.T) {
	request := StatusRequest{ControllerID: "c-0123456789abcdef", ClusterProto: "1.0", AckSeq: 7}
	data, err := json.Marshal(request)
	if err != nil || string(data) != `{"controller_id":"c-0123456789abcdef","cluster_proto":"1.0","ack_seq":7}` {
		t.Fatalf("status 请求 = %s err=%v", data, err)
	}
	var decoded StatusRequest
	if err := json.Unmarshal([]byte(`{"ack_seq":18446744073709551615}`), &decoded); err != nil || decoded.AckSeq != 1<<64-1 {
		t.Fatalf("读回 = %+v err=%v", decoded, err)
	}
	if err := json.Unmarshal([]byte(`{"ack_seq":-1}`), &decoded); err == nil {
		t.Fatal("负的 ack_seq 应解码失败")
	}
}

// TestNodeSettingsValidate node-settings：至少写一项，browser_nice 为 0 到 19（两端有效）；错误不回显取值；回答的编码
func TestNodeSettingsValidate(t *testing.T) {
	if err := (NodeSettings{}).Validate(); err == nil || !strings.Contains(err.Error(), "browser_nice") {
		t.Fatalf("没写任何一项应报错：%v", err)
	}
	for _, nice := range []int{0, 19, 5} {
		if err := (NodeSettings{BrowserNice: &nice}).Validate(); err != nil {
			t.Fatalf("browser_nice=%d 应有效：%v", nice, err)
		}
	}
	for _, nice := range []int{-1, 20, -20} {
		err := (NodeSettings{BrowserNice: &nice}).Validate()
		if err == nil || err.Error() != "browser_nice 必须是 0 到 19 的整数" {
			t.Fatalf("browser_nice=%d 应报错：%v", nice, err)
		}
	}
	var settings NodeSettings
	if err := json.Unmarshal([]byte(`{"browser_nice":7}`), &settings); err != nil || settings.BrowserNice == nil || *settings.BrowserNice != 7 {
		t.Fatalf("解码 = %+v err=%v", settings, err)
	}
	if data, err := json.Marshal(settings); err != nil || string(data) != `{"browser_nice":7}` {
		t.Fatalf("编码 = %s err=%v", data, err)
	}
	nice := 7
	if data, err := json.Marshal(NodeSettingsResult{Applied: true, BrowserNice: &nice}); err != nil || string(data) != `{"applied":true,"browser_nice":7}` {
		t.Fatalf("回答 = %s err=%v", data, err)
	}
}
