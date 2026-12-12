package cluster

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// statusOf 返回一个协议版本为 proto、状态为 state（惰性时原因为 reason）的节点状态
func statusOf(proto, state, reason string) *NodeStatus {
	return &NodeStatus{NodeID: "n-0a1b2c3d", ClusterProto: proto, State: state, InertReason: reason}
}

// nodeStateSim 按主控轮询的方式改 NodeStateInput 并算派生状态（每一步的结果作为下一步的 Previous）
type nodeStateSim struct {
	t  *testing.T
	in NodeStateInput
}

func (sim *nodeStateSim) derive() string {
	state := DeriveNodeState(sim.in)
	sim.in.Previous = state
	return state
}

func (sim *nodeStateSim) success(status *NodeStatus) string {
	sim.in.Status, sim.in.LastSuccess = status, sim.in.Now
	sim.in.Successes++
	sim.in.StatusFailures = 0
	return sim.derive()
}

func (sim *nodeStateSim) failure() string {
	sim.in.StatusFailures++
	sim.in.Successes = 0
	return sim.derive()
}

func (sim *nodeStateSim) expect(step, got, want string) {
	sim.t.Helper()
	if got != want {
		sim.t.Fatalf("%s：派生状态 %s，期望 %s（输入 %+v）", step, got, want, sim.in)
	}
}

// TestDeriveNodeState §0.8 的每一行与各个转换：连接中 → 就绪；就绪在第 3 次失败（不是第 2 次）进入疑似失联；疑似失联 90 秒后失联；
// 失联在第 2 次成功（不是第 1 次）才恢复；主机密钥变了、密钥被拒绝、重启中按这个顺序优先，都优先于连接情况；记录的状态优先于一切；
// 已认领 → 运行
func TestDeriveNodeState(t *testing.T) {
	start := time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)
	ready := statusOf("1.0", NodeStateInert, InertUnclaimed)
	healthy := NodeStateInput{Record: NodeRecordReady, Connected: true, Successes: 5, LastSuccess: start, Now: start.Add(5 * time.Second),
		Status: ready}
	with := func(change func(*NodeStateInput)) NodeStateInput {
		in := healthy
		change(&in)
		return in
	}
	for _, test := range []struct {
		name string
		in   NodeStateInput
		want string
	}{
		{"就绪", healthy, NodeStateReady},
		{"删除中优先于一切", with(func(in *NodeStateInput) { in.Record, in.HostKeyChanged, in.Status = NodeRecordDeleting, true, nil }),
			NodeStateDeleting},
		{"装机中优先于连接情况", with(func(in *NodeStateInput) { in.Record, in.KeyRefused, in.Connected = NodeRecordProvisioning, true, false }),
			NodeStateProvisioning},
		{"装机失败、还没有状态", with(func(in *NodeStateInput) {
			in.Record, in.Status, in.HostKeyChanged = NodeRecordProvisionFailed, nil, true
		}),
			NodeStateProvisionFailed},
		{"装机失败、连上之后按状态", with(func(in *NodeStateInput) { in.Record = NodeRecordProvisionFailed }), NodeStateReady},
		{"主机密钥变了", with(func(in *NodeStateInput) { in.HostKeyChanged, in.KeyRefused, in.Connected = true, true, false }),
			NodeStateHostKeyChanged},
		{"主控密钥被拒绝", with(func(in *NodeStateInput) { in.KeyRefused, in.StatusFailures = true, 9 }), NodeStateKeyRefused},
		{"重启中不报失联", with(func(in *NodeStateInput) { in.Restarting, in.Now, in.Connected = true, start.Add(time.Hour), false }),
			NodeStateRestarting},
		// §0.8 第一条成立的为准：主机密钥变了 > 主控密钥被拒绝 > 重启中
		{"主机密钥变了优先于重启中", with(func(in *NodeStateInput) { in.HostKeyChanged, in.Restarting = true, true }), NodeStateHostKeyChanged},
		{"主控密钥被拒绝优先于重启中", with(func(in *NodeStateInput) { in.KeyRefused, in.Restarting = true, true }), NodeStateKeyRefused},
		{"连接中", with(func(in *NodeStateInput) { in.Status, in.Successes, in.Connected = nil, 0, false }), NodeStateConnecting},
		{"连接中、失败 2 次", with(func(in *NodeStateInput) { in.Status, in.Successes, in.StatusFailures = nil, 0, 2 }), NodeStateConnecting},
		{"一直连不上、失败 3 次", with(func(in *NodeStateInput) { in.Status, in.Successes, in.StatusFailures = nil, 0, 3 }), NodeStateSuspect},
		{"一直连不上、90 秒", with(func(in *NodeStateInput) {
			in.Status, in.Successes, in.StatusFailures, in.Now = nil, 0, 3, start.Add(LostAfter)
		}), NodeStateLost},
		{"失联", with(func(in *NodeStateInput) { in.Now, in.StatusFailures = start.Add(LostAfter), 1 }), NodeStateLost},
		{"89 秒还不算失联", with(func(in *NodeStateInput) { in.Now = start.Add(LostAfter - time.Second) }), NodeStateReady},
		{"保活失败 3 次", with(func(in *NodeStateInput) { in.KeepaliveFailures = 3 }), NodeStateSuspect},
		{"保活失败 2 次", with(func(in *NodeStateInput) { in.KeepaliveFailures = 2 }), NodeStateReady},
		{"状态查询失败 3 次", with(func(in *NodeStateInput) { in.StatusFailures, in.Successes = 3, 0 }), NodeStateSuspect},
		{"控制连接断开", with(func(in *NodeStateInput) { in.Connected = false }), NodeStateSuspect},
		{"疑似失联、1 次成功仍保持", with(func(in *NodeStateInput) { in.Previous, in.Successes = NodeStateSuspect, 1 }), NodeStateSuspect},
		{"失联、1 次成功仍保持", with(func(in *NodeStateInput) { in.Previous, in.Successes = NodeStateLost, 1 }), NodeStateLost},
		{"疑似失联、2 次成功恢复", with(func(in *NodeStateInput) { in.Previous, in.Successes = NodeStateSuspect, 2 }), NodeStateReady},
		{"协议主版本不同", with(func(in *NodeStateInput) { in.Status = statusOf("2.0", NodeStateInert, InertUnclaimed) }), NodeStateIncompatible},
		{"协议写法不对", with(func(in *NodeStateInput) { in.Status = statusOf("", NodeStateInert, InertUnclaimed) }), NodeStateIncompatible},
		{"永久惰性", with(func(in *NodeStateInput) { in.Status = statusOf("1.0", NodeStateInert, InertModeMismatch) }), NodeStateInert},
		{"惰性原因未知", with(func(in *NodeStateInput) { in.Status = statusOf("1.0", NodeStateInert, InertReasonUnknown) }), NodeStateInert},
		{"状态不认识", with(func(in *NodeStateInput) { in.Status = statusOf("1.1", "", "") }), NodeStateInert},
		{"已认领 → 运行", with(func(in *NodeStateInput) { in.Status = statusOf("1.3", NodeStateClaimed, "") }), NodeStateRunning},
		{"等待认领", with(func(in *NodeStateInput) { in.HoldsAccounts = true }), NodeStateWaitingClaim},
		{"永久惰性不算等待认领", with(func(in *NodeStateInput) {
			in.HoldsAccounts, in.Status = true, statusOf("1.0", NodeStateInert, InertEpochsInvalid)
		}), NodeStateInert},
	} {
		if got := DeriveNodeState(test.in); got != test.want {
			t.Errorf("%s：DeriveNodeState = %s，期望 %s", test.name, got, test.want)
		}
	}

	// 按轮询的顺序：连接中 → 就绪 → 第 3 次失败疑似失联 → 90 秒失联 → 第 2 次成功恢复
	sim := &nodeStateSim{t: t, in: NodeStateInput{Record: NodeRecordReady, LastSuccess: start, Now: start}}
	sim.expect("开始", sim.derive(), NodeStateConnecting)
	sim.in.Connected = true
	sim.in.Now = start.Add(5 * time.Second)
	sim.expect("第 1 次失败", sim.failure(), NodeStateConnecting)
	sim.expect("第 1 次成功", sim.success(ready), NodeStateReady)
	for index := range 2 {
		sim.in.Now = sim.in.Now.Add(5 * time.Second)
		sim.expect("就绪后第 "+string(rune('1'+index))+" 次失败", sim.failure(), NodeStateReady)
	}
	sim.in.Now = sim.in.Now.Add(5 * time.Second)
	sim.expect("就绪后第 3 次失败", sim.failure(), NodeStateSuspect)
	lastSuccess := sim.in.LastSuccess
	sim.in.Now = lastSuccess.Add(LostAfter - time.Millisecond)
	sim.expect("差 1 毫秒到 90 秒", sim.failure(), NodeStateSuspect)
	sim.in.Now = lastSuccess.Add(LostAfter)
	sim.expect("90 秒", sim.failure(), NodeStateLost)
	sim.in.Now = sim.in.Now.Add(5 * time.Second)
	sim.expect("失联后第 1 次成功", sim.success(ready), NodeStateLost)
	sim.in.Now = sim.in.Now.Add(5 * time.Second)
	sim.expect("失联后第 2 次成功", sim.success(ready), NodeStateReady)
	// 疑似失联之间夹一次失败：重新数
	sim.in.Connected, sim.in.Successes = false, 0
	sim.expect("控制连接断开（连续成功清零）", sim.derive(), NodeStateSuspect)
	sim.in.Connected = true
	sim.expect("重连后第 1 次成功", sim.success(ready), NodeStateSuspect)
	sim.expect("又失败 1 次", sim.failure(), NodeStateSuspect)
	sim.expect("重新数第 1 次成功", sim.success(ready), NodeStateSuspect)
	sim.expect("第 2 次成功", sim.success(statusOf("1.0", NodeStateClaimed, "")), NodeStateRunning)
	// 主机密钥变了优先于此刻的连接情况；改回来之后照常按状态
	sim.in.HostKeyChanged = true
	sim.expect("主机密钥变了", sim.failure(), NodeStateHostKeyChanged)
	sim.in.HostKeyChanged = false
	sim.expect("重新确认之后", sim.success(ready), NodeStateReady)
}

// TestRestarted 节点进程重启按启动时刻（time − boot_ms）判断：前移 3 秒为真；boot_ms 变大但启动时刻前移了也为真；同一时刻 ±1 秒抖动为假
func TestRestarted(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	first := &NodeStatus{Time: at, BootMS: 60000}
	if got := BootInstant(first); !got.Equal(at.Add(-time.Minute)) {
		t.Fatalf("BootInstant = %v", got)
	}
	if !BootInstant(nil).IsZero() {
		t.Fatal("nil 的启动时刻应为零值")
	}
	for _, test := range []struct {
		name string
		next *NodeStatus
		want bool
	}{
		{"启动时刻前移 3 秒", &NodeStatus{Time: at.Add(5 * time.Second), BootMS: 2000}, true},
		{"boot_ms 更大但启动时刻前移了", &NodeStatus{Time: at.Add(10 * time.Minute), BootMS: 300000}, true},
		{"5 秒后同一次启动", &NodeStatus{Time: at.Add(5 * time.Second), BootMS: 65000}, false},
		{"抖动 +1 秒", &NodeStatus{Time: at.Add(5 * time.Second), BootMS: 64000}, false},
		{"抖动 -1 秒", &NodeStatus{Time: at.Add(5 * time.Second), BootMS: 66000}, false},
		{"恰好 2 秒不算", &NodeStatus{Time: at.Add(5 * time.Second), BootMS: 63000}, false},
	} {
		if got := Restarted(BootInstant(first), BootInstant(test.next)); got != test.want {
			t.Errorf("%s：Restarted = %t，期望 %t", test.name, got, test.want)
		}
	}
	if Restarted(time.Time{}, at) || Restarted(at, time.Time{}) {
		t.Fatal("没有上一次（或这一次）的启动时刻时不算重启")
	}
}

// TestValidateNodeStatusStrings 会进日志与页面的字符串（D53）：合规的不动；不合规的清空（惰性原因改为“未知”）并返回字段名
func TestValidateNodeStatusStrings(t *testing.T) {
	valid := statusOf("1.0", NodeStateInert, InertUnclaimed)
	valid.Version = NodeVersion{SHA256: strings.Repeat("0f", 32), Revision: "abc1234"}
	before := *valid
	if invalid := ValidateNodeStatusStrings(valid); invalid != nil || !reflect.DeepEqual(*valid, before) {
		t.Fatalf("合规的状态不应改动：%v %+v", invalid, valid)
	}
	for _, status := range []*NodeStatus{
		statusOf("1.0", NodeStateClaimed, ""), statusOf("123.456", NodeStateInert, InertEpochsInvalid),
		{ClusterProto: "1.0", State: NodeStateInert, InertReason: InertIdentityMissing, Version: NodeVersion{Revision: strings.Repeat("a", 64)}},
	} {
		if invalid := ValidateNodeStatusStrings(status); invalid != nil {
			t.Fatalf("合规的状态报了 %v：%+v", invalid, status)
		}
	}
	bad := statusOf("1.0\n|x", "claimed\n", "unclaimed|x")
	bad.Version = NodeVersion{SHA256: strings.Repeat("0f", 31) + "0", Revision: "abc|123", Modified: true}
	invalid := ValidateNodeStatusStrings(bad)
	want := []string{"cluster_proto", "version.revision", "version.sha256", "state", "inert_reason"}
	if !slices.Equal(invalid, want) {
		t.Fatalf("不合规的字段 = %v，期望 %v", invalid, want)
	}
	if bad.ClusterProto != "" || bad.Version.Revision != "" || bad.Version.SHA256 != "" || bad.State != "" ||
		bad.InertReason != InertReasonUnknown || !bad.Version.Modified {
		t.Fatalf("改过之后 = %+v", bad)
	}
	for _, test := range []struct {
		status *NodeStatus
		field  string
	}{
		{statusOf("1.0.0", NodeStateInert, InertUnclaimed), "cluster_proto"},
		{statusOf("1234.0", NodeStateInert, InertUnclaimed), "cluster_proto"},
		{statusOf("", NodeStateInert, InertUnclaimed), "cluster_proto"},
		{&NodeStatus{ClusterProto: "1.0", State: NodeStateInert, Version: NodeVersion{Revision: "ABC1234"}}, "version.revision"},
		{&NodeStatus{ClusterProto: "1.0", State: NodeStateInert, Version: NodeVersion{Revision: "abc123"}}, "version.revision"},
		{&NodeStatus{ClusterProto: "1.0", State: NodeStateInert, Version: NodeVersion{SHA256: strings.Repeat("0F", 32)}}, "version.sha256"},
		{statusOf("1.0", NodeStateInert, "future_reason"), "inert_reason"},
	} {
		if got := ValidateNodeStatusStrings(test.status); !slices.Equal(got, []string{test.field}) {
			t.Errorf("%+v：不合规的字段 = %v，期望 [%s]", test.status, got, test.field)
		}
	}
	if ValidateNodeStatusStrings(nil) != nil {
		t.Fatal("nil 应返回 nil")
	}
}
