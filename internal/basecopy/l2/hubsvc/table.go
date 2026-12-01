package hubsvc

// table.go 是 P16 的会话表与限流：Hub 允许**多个**客户端同时在线上，但每条
// 连接都必须先是"表里的一行"，否则并发就无法运维——没有表，就只能靠"连得上就是
// 好的"这种猜测来判断服务状态。
//
// 三条口径：
//
//  1. **容量**：同时在线会话上限 `MaxSessions`；单设备（同一 `node_id`）只允许一个
//     在线会话——同一把设备钥并发两条连接，等于让两个进程共用一个身份，回合串行
//     的前提就没了。
//  2. **限流窗口只压"未到 hello"的连接**（窗口与次数复用 `pairing` 口径）：合法客户端
//     第一帧必是 `hello`，故这条限速不会碰到重连；失败退避仍由 `Failures` 负责（§8）。
//  3. **表只记标识**：会话 id、设备、用户、场景、就绪时刻与回合数；不记正文、不记
//     对端地址以外的隐私事实。

import (
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/pairing"
)

const (
	// MaxSessions 是同时在线会话上限（本地部署够用，且不会把内存与文件句柄撑爆）。
	MaxSessions = 16
	// MaxSessionsPerDevice 是单设备并发会话上限：1，即"一设备一在线"。
	MaxSessionsPerDevice = 1
	// RateWindow / RateMax 复用配对口径（一分钟 5 次），但**只用于"未到 hello"的来源**：
	// 连 hello 都发不出的连接是扫描/垃圾流量，压住它不会误伤任何合法客户端。
	// 合法设备的"多次失败后重连成功"不动它——那条路径由 §8 的失败退避负责。
	RateWindow = pairing.RateWindow
	RateMax    = pairing.RateMax
)

// 会话表拒绝的三个明细（对外仍只回 `AUTH_FAILED`，细节进审计与日志）。
const (
	// DetailSessionLimit 表示在线会话已达上限。
	DetailSessionLimit = "SESSION_LIMIT"
	// DetailDeviceLimit 表示同设备已有在线会话。
	DetailDeviceLimit = "SESSION_DEVICE_LIMIT"
	// DetailAttachRate 表示来源的"未到 hello"连接数超窗口。
	DetailAttachRate = "SESSION_ATTACH_RATE"
)

// SessionView 是一条在线会话的只读视图（供 health 与日志使用）。
type SessionView struct {
	Session string
	NodeID  string
	Device  string
	User    string
	Scene   string
	ReadyAt time.Time
	Turns   int
}

// sessionEntry 是表里的一行。
type sessionEntry struct {
	session string
	nodeID  string
	device  string
	user    string
	scene   string
	readyAt time.Time
	turns   int
	// kick 让"同设备新连接上来"时把旧会话踢下去（T9/H6）：表本身不认识连接，
	// 只能由连接方在登记时把"关门动作"交进来。
	kick func()
}

// sessionTable 是并发安全的在线会话表 + 来源尝试限速器。
type sessionTable struct {
	mu   sync.Mutex
	live map[string]*sessionEntry
	bad  map[string][]time.Time
	now  func() time.Time
}

func newSessionTable() *sessionTable {
	return &sessionTable{
		live: map[string]*sessionEntry{},
		bad:  map[string][]time.Time{},
		now:  time.Now,
	}
}

// gate 判某来源是否已被"未到 hello"的连接刷满窗口；只读，不计数。
//
// 为什么只对"未到 hello"计数：合法客户端的第一帧必然是 `hello`，它们的重连节奏由
// §8 的失败退避管；而连 hello 都发不出的连接是扫描/垃圾流量，才需要窗口压制。
func (t *sessionTable) gate(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.pruneBad(key)) < RateMax
}

// markBad 记一条"未到 hello 就结束"的连接。
func (t *sessionTable) markBad(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.bad[key] = append(t.pruneBad(key), t.now())
}

// pruneBad 修剪窗口外记录并返回窗口内的切片（调用方须持锁）。
func (t *sessionTable) pruneBad(key string) []time.Time {
	cut := t.now().Add(-RateWindow)
	keep := t.bad[key][:0]
	for _, at := range t.bad[key] {
		if at.After(cut) {
			keep = append(keep, at)
		}
	}
	if len(keep) == 0 {
		delete(t.bad, key)
		return nil
	}
	t.bad[key] = keep
	return keep
}

// badCount 返回某来源窗口内的"未到 hello"计数（测试用）。
func (t *sessionTable) badCount(key string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.pruneBad(key))
}

// enter 在认证通过后把会话登记进表；容量超限即拒，同设备在线则**踢旧纳新**。
//
// T9（H6）：单设备仍只允许一条在线会话（回合串行的前提不变），但处置从"拒新"
// 改成"踢旧"。为什么：旧会话的 `leave` 在收尾 `defer` 里，对端 TCP 半死时要占满
// `TurnIdleTimeout`（30s）才退出，而客户端重连间隔是 500ms；"拒新"会把一次正常的
// 快速重连变成"设备被撤销"，且对外只回 `AUTH_FAILED`，用户无从判断。
// 踢旧的方向也对：新连接刚验过签名、带着最新能力声明，旧连接才是该让位的那个。
//
// `kick` 在锁外调用：关连接会触发旧连接自己的收尾（可能再碰这张表），持锁关会自锁。
func (t *sessionTable) enter(session, nodeID, device, user, scene string, kick func()) (bool, string, []string) {
	t.mu.Lock()
	// 先判容量，口径是"踢完之后的行数"：同设备旧行马上会被摘掉，不该算进上限。
	live := len(t.live)
	for id, e := range t.live {
		if e.nodeID == nodeID && id != session {
			live--
		}
	}
	if live >= MaxSessions {
		// 容量上限是硬约束：踢人腾位会让"在线数"失去意义，宁可拒。
		t.mu.Unlock()
		return false, DetailSessionLimit, nil
	}
	var kicked []string
	var kicks []func()
	for id, e := range t.live {
		if e.nodeID == nodeID && id != session {
			kicked = append(kicked, id)
			if e.kick != nil {
				kicks = append(kicks, e.kick)
			}
			delete(t.live, id)
		}
	}
	t.live[session] = &sessionEntry{session: session, nodeID: nodeID, device: device,
		user: user, scene: scene, readyAt: t.now(), kick: kick}
	t.mu.Unlock()
	for _, k := range kicks {
		k()
	}
	return true, "", kicked
}

// leave 把会话从表里删掉；重复调用无副作用（断线路径可能被走两次）。
func (t *sessionTable) leave(session string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.live, session)
}

// turn 给某会话记一个回合数（幂等性只影响计数，不影响判定）。
func (t *sessionTable) turn(session string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.live[session]; ok {
		e.turns++
	}
}

// count 返回在线会话数。
func (t *sessionTable) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.live)
}

// snapshot 返回在线会话的只读副本（按会话 id 排序，便于比对）。
func (t *sessionTable) snapshot() []SessionView {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]SessionView, 0, len(t.live))
	for _, e := range t.live {
		out = append(out, SessionView{Session: e.session, NodeID: e.nodeID, Device: e.device,
			User: e.user, Scene: e.scene, ReadyAt: e.readyAt, Turns: e.turns})
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Session < out[j-1].Session; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// Sessions 暴露在线会话视图（health 与运维用；不含正文）。
func (a *Authenticator) Sessions() []SessionView {
	if a == nil || a.table == nil {
		return nil
	}
	return a.table.snapshot()
}

// SessionCount 返回在线会话数。
func (a *Authenticator) SessionCount() int {
	if a == nil || a.table == nil {
		return 0
	}
	return a.table.count()
}
