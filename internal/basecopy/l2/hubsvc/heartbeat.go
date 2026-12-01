package hubsvc

// heartbeat.go 是 P13.4 的 Hub 侧心跳：`ready` 会话内按间隔发 `ping`，
// 收到 `pong` 复位；连续无 `pong` 按 `heartbeat.Tracker` 迁状态。
//
// 三条边界：
//   - 只在 `ready` 会话内收发（本文件的所有入口都在 `serveTurns` 之后），握手阶段不心跳；
//   - 间隔、超时、阈值一律取 `heartbeat` 包常量（测试可注入更短的间隔，生产默认值不改）；
//   - 心跳失败只影响会话状态 + 审计，**不**改授权面、不写 `effective_caps`（I4/C12）。

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/heartbeat"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// 摘要缺省占位：`hornetd` 正常从 `closure.lock` 取真值；测试与工具未提供时用占位，
// 让"载荷必填"与"值从哪来"两件事分开——缺值不静默变成空串，也不伪造摘要。
const (
	// SceneDigestUnset 表示未注入场景摘要。
	SceneDigestUnset = "sha256:scene-unset"
	// CompositionRootUnset 表示未注入组合根。
	CompositionRootUnset = "sha256:composition-unset"
)

// hbInterval 返回生效的心跳间隔。
func (a *Authenticator) hbInterval() time.Duration {
	if a.hbEvery > 0 {
		return a.hbEvery
	}
	return heartbeat.Interval * time.Second
}

// hbTimeout 返回生效的心跳超时。
func (a *Authenticator) hbTimeout() time.Duration {
	if a.hbLimit > 0 {
		return a.hbLimit
	}
	return heartbeat.Timeout * time.Second
}

// payload 组本端 ping 载荷：摘要取装配参数，状态固定 `contract_ready`（进循环即 ready）。
//
// T17：`capability_digest` 填**本会话在 `contract/offer` 记下的端侧能力摘要**。
// 它是"端侧能力版本提示"的比对基准（§8.3）：Hub 说"我记住的版本是这个"，端侧 pong 回
// "我现在是这个"，两者不等就是能力漂移。此前这里恒缺该字段，`Compare` 的
// `CapabilityOnly` 分支因此永远不成立——漂移检测只剩三个 root 在跑。
// 记不到摘要时留空（omitempty 即不出现）：宁可不判，也不编一个值出来。
func (l *turnLoop) payload() heartbeat.Payload {
	root, _ := wire.ContractRoot(l.a.visibleCaps)
	sd := l.a.sceneDigest
	if sd == "" {
		sd = SceneDigestUnset
	}
	cr := l.a.compRoot
	if cr == "" {
		cr = CompositionRootUnset
	}
	return heartbeat.Payload{
		Kind:             heartbeat.KindPing,
		TsMono:           time.Now().UnixMilli(),
		CompositionRoot:  cr,
		ContractRoot:     root,
		SceneDigest:      sd,
		Epoch:            1,
		CapabilityDigest: l.sess.NodeCapsDigest(),
		Status:           heartbeat.StatusReady,
	}
}

// startHeartbeat 起一个只发 ping、只判超时的协程；返回停止函数。
//
// 不用 `time.AfterFunc` 链：ticker 的停止是确定的，链式定时器在会话结束时
// 容易留下一次已排队的回调，写到已关闭的连接上。
func (l *turnLoop) startHeartbeat() func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(done)
		t := time.NewTicker(l.a.hbInterval())
		defer t.Stop()
		now := time.Now().UnixMilli()
		atomic.StoreInt64(&l.lastPongMs, now)
		atomic.StoreInt64(&l.lastReadMs, now)
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			// T2 / H28（D-199）：判据只看"有没有 pong"，读侧进展只作诊断、**不豁免**。
			//
			// T2 的原写法是"读有进展 ⇒ 不计 miss 且 `ResetMiss()`"，方向是反的：
			// `lastReadMs` 新鲜说明我们**在读**（且读协程会就地处理 pong），
			// 此时仍然没有 pong 只能是对端不回——这正是应当计数的那种失联。
			// 更糟的是那条 `ResetMiss()` 会把已累计的 miss 抹掉，
			// 于是一个"一直发业务帧、从不回 pong"的对端永远攒不到阈值（H28）。
			//
			// 读侧停住时也不再豁免：契约 §8.2 的 `timeout` 判据本就是"未收到 pong"，
			// 而"对端一个帧都不发"同样是失联（静默连接不能靠豁免活着）。
			// 读侧停住只额外落一条 `read_blocked` 诊断事实，说明"卡在读侧"——
			// 它解释原因，不改变判定，也不清 miss。
			if nowMs := time.Now().UnixMilli(); nowMs-atomic.LoadInt64(&l.lastPongMs) > l.a.hbTimeout().Milliseconds() {
				if stale := nowMs - atomic.LoadInt64(&l.lastReadMs); stale > l.a.hbTimeout().Milliseconds() {
					if atomic.CompareAndSwapInt32(&l.readBlocked, 0, 1) {
						l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
							"reason": "read_blocked", "read_stale_ms": stale,
						})
					}
				}
				l.hbMu.Lock()
				action := l.hb.OnMiss()
				miss := l.hb.Miss()
				l.hbMu.Unlock()
				switch action {
				case heartbeat.ActionDegraded:
					l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
						"reason": "heartbeat_missed", "miss": miss,
					})
				case heartbeat.ActionDisconnect:
					l.a.event(audit.TypeSessionDisconnected, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
						"reason": "heartbeat_timeout", "miss": miss,
					})
					_ = l.conn.Close()
					return
				}
			}
			if err := l.sendPing(); err != nil {
				// 写不出去就是连接已坏：交给读循环感知（关闭后 Read 立即返回错误）。
				// T1 起 `writeFrame` 已经在超时时记 `write_timeout` 并关连接，这里不再重复记。
				return
			}
		}
	}()
	return func() {
		once.Do(func() { close(stop) })
		<-done
	}
}

// sendPing 发一帧 ping，`seq_hint` 与帧 `seq` 取同一自增值。
func (l *turnLoop) sendPing() error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	p := l.payload()
	l.seq++
	p.SeqHint = uint64(l.seq)
	raw, err := wire.EncodeHeartbeat(p, l.seq, l.tag, l.sealer)
	if err != nil {
		return err
	}
	// C4（D-189）：心跳 ping 与控制帧同队列，不被数据帧挡住。
	return l.writer().submit(raw, l.writeBudgetFor(), true)
}

// handlePong 处理一帧 pong：形状校验 → 时钟偏离 → 漂移 → 复位计数。
// 返回 false 表示连接应当结束（只发生在形状非法时）。
func (l *turnLoop) handlePong(body map[string]any) bool {
	p, err := wire.ParseHeartbeat(body)
	if err != nil {
		l.reject(CodeBadIntent, "心跳载荷不可解："+err.Error())
		return false
	}
	if p.Kind != heartbeat.KindPong {
		l.reject(CodeBadIntent, "控制面收到非 pong 心跳："+p.Kind)
		return false
	}
	if err := heartbeat.Validate(p); err != nil {
		l.reject(CodeBadIntent, "心跳载荷不合规："+err.Error())
		return false
	}

	nowMs := time.Now().UnixMilli()
	if !l.hb.OnClockSkew(nowMs - p.ServerTime) {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": "clock_skew", "skew_ms": nowMs - p.ServerTime,
		})
	}

	drift := heartbeat.Compare(l.payload(), p)
	if !drift.Empty() || drift.CapabilityOnly {
		l.hbMu.Lock()
		action := l.hb.OnDrift(drift, p.Status, nowMs)
		l.hbMu.Unlock()
		l.a.event(audit.TypeContractDriftDetected, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"fields": drift.Fields, "capability_only": drift.CapabilityOnly,
			"action": action,
		})
	}

	l.hbMu.Lock()
	action := l.hb.OnPong()
	l.hbMu.Unlock()
	atomic.StoreInt64(&l.lastPongMs, time.Now().UnixMilli())
	// 收到 pong 说明对端还在、读侧也没卡死：清掉 read_blocked 标记，下一个阻塞期可再记一条。
	atomic.StoreInt32(&l.readBlocked, 0)
	if action == heartbeat.ActionReconcile {
		// 从 degraded 恢复：只记一条，重对账由 P14 的 contract/reconcile 承接。
		l.a.event(audit.TypeSessionResumed, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": "heartbeat_recovered",
		})
	}
	return true
}

// replyPing 收到对端 ping 时回 pong（同一份载荷，换 `kind` 与 `server_time`）。
func (l *turnLoop) replyPing(body map[string]any) bool {
	p, err := wire.ParseHeartbeat(body)
	if err != nil {
		l.reject(CodeBadIntent, "心跳载荷不可解："+err.Error())
		return false
	}
	if p.Kind != heartbeat.KindPing {
		l.reject(CodeBadIntent, "控制面收到非 ping 心跳："+p.Kind)
		return false
	}
	if err := heartbeat.Validate(p); err != nil {
		l.reject(CodeBadIntent, "心跳载荷不合规："+err.Error())
		return false
	}
	p.Kind = heartbeat.KindPong
	p.ServerTime = time.Now().UnixMilli()
	return l.sendHeartbeatPayload(p)
}

// sendHeartbeatPayload 发一帧任意心跳载荷（pong 用）。
func (l *turnLoop) sendHeartbeatPayload(p heartbeat.Payload) bool {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	l.seq++
	p.SeqHint = uint64(l.seq)
	raw, err := wire.EncodeHeartbeat(p, l.seq, l.tag, l.sealer)
	if err != nil {
		l.a.note(l.sess, "write_heartbeat_failed", map[string]any{"err": err.Error()})
		return false
	}
	// C4（D-189）：心跳走**控制队列**，不排在数据帧后面。
	if err := l.writer().submit(raw, l.writeBudgetFor(), true); err != nil {
		l.a.note(l.sess, "write_heartbeat_failed", map[string]any{"err": err.Error()})
		return false
	}
	return true
}
