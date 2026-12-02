// Package memrecall 是「记忆进回合」的接线面：把 `ports.Cognition` 的召回一半
// 接到 `memorygovernance` 治理端口上，让回合循环里的 `recallMemory` 真正落到 durable 后端。
//
// 为什么只接召回、不接反思：`Cognition` 的两个方法在底座里是**同一个入口**，但语义完全
// 不同——召回是"取摘要注入"，反思是"机械对账 + lesson 出口"。反思引擎属阶段 4 的认知层，
// 这里明确不实现，`Settle` 返回 `ErrReflectNotConnected`，回合循环按既有口径记
// `session/degraded`（`reason=reflect_failed`）后继续，**不把"没实现"伪装成"零断言已对账"**。
//
// fail-closed 的口径沿用底座：召回失败（审计不可写、跨用户、未声明 durable）时返回错误，
// 命中集必须为空；回合循环记降级、继续跑——记忆坏了不能连累回复。
package memrecall

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memorygovernance"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memoryscopedim"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ports"
)

// ErrReflectNotConnected 表示反思引擎尚未接线（阶段 4 交付）。
var ErrReflectNotConnected = errors.New("memrecall: 反思未接线（Settle 不实现）")

// Config 是接线参数。
type Config struct {
	// SceneRef 是本场景的定位串（进审计的 `scene_ref`）。
	SceneRef string
	// SceneID 是记忆 scope 的 `scene_id`；空则退化为 SceneRef。
	SceneID string
	// DefaultRecall 对应场景声明 `settings.memory.default_recall`。
	// 为 false 时**不召回、不落事件**：默认不召回不是"召回了但不注入"（§17.1）。
	DefaultRecall bool
	// Kind 是记忆维度，durable 召回必须由场景显式声明（此处即 DefaultRecall=true）。
	Kind string
}

// Bridge 实现 `ports.Cognition` 的召回部分。
type Bridge struct {
	port *memorygovernance.Port
	cfg  Config
}

// New 构造接线面；port 为 nil 时返回一个"未声明召回"的桥（Injecting=false），不报错——
// 与底座一致：没有治理端口等于本进程不召回，而不是"召回了但不给看"。
func New(port *memorygovernance.Port, cfg Config) *Bridge {
	if cfg.SceneID == "" {
		cfg.SceneID = cfg.SceneRef
	}
	if cfg.Kind == "" {
		cfg.Kind = memoryscopedim.KindDurable
	}
	return &Bridge{port: port, cfg: cfg}
}

// Injecting 报告本场景是否声明了召回归。
func (b *Bridge) Injecting() bool {
	return b != nil && b.port != nil && b.cfg.DefaultRecall
}

// Recall 经治理端口取命中摘要（只 digest，不返回正文）。
//
// 出错时一定返回空命中：调用方拿到的错误与空集必须同时成立，否则"降级了但记忆还是注进去了"。
func (b *Bridge) Recall(requester, sceneID, query string) ([]string, error) {
	if !b.Injecting() {
		return nil, nil
	}
	if strings.TrimSpace(requester) == "" {
		return nil, errors.New("memrecall: 缺 requester")
	}
	scope := memoryscopedim.Scope{UserID: requester, SceneID: b.cfg.SceneID, Kind: b.cfg.Kind}
	hits, err := b.port.Recall(memorygovernance.RecallRequest{
		Scope: scope, Query: query, Requester: requester,
		SceneRef: b.cfg.SceneRef, SceneID: b.cfg.SceneID,
	})
	if err != nil {
		return nil, err
	}
	digests := make([]string, 0, len(hits))
	for _, h := range hits {
		digests = append(digests, h.Digest)
	}
	return digests, nil
}

// Settle 是反思入口，本阶段未接线：显式返回错误，绝不返回"零断言已对账"。
func (b *Bridge) Settle(turnID, userID string, ev []ports.TraceEvent) (ports.SettleResult, error) {
	return ports.SettleResult{}, ErrReflectNotConnected
}

// Write 经治理端口写一条 durable 记忆，返回摘要。
//
// 为什么写入口必须走治理端口而不是直接落 Backend：scope 校验、保留期、审计事件、
// fail-closed 都在端口里。绕过去写库，库里有数据、链上没事件——等于证据缺失。
func (b *Bridge) Write(userID, key string, body []byte, reason string, ttl time.Duration) (string, error) {
	if b == nil || b.port == nil {
		return "", errors.New("memrecall: 未装配治理端口")
	}
	if strings.TrimSpace(userID) == "" || strings.TrimSpace(key) == "" {
		return "", errors.New("memrecall: 缺 user_id 或 key")
	}
	if strings.TrimSpace(reason) == "" {
		return "", errors.New("memrecall: 缺写入理由")
	}
	scope := memoryscopedim.Scope{UserID: userID, SceneID: b.cfg.SceneID, Kind: b.cfg.Kind}
	return b.port.Write(memorygovernance.WriteRequest{
		Scope: scope, Key: key, Body: body, Reason: reason,
		UserID: userID, SceneRef: b.cfg.SceneRef, TTL: ttl,
	})
}

// Forget 按 key 级联删除（tombstone），返回删掉的记录数。
func (b *Bridge) Forget(userID, reason string, keys []string) (int, error) {
	if b == nil || b.port == nil {
		return 0, errors.New("memrecall: 未装配治理端口")
	}
	if strings.TrimSpace(userID) == "" || len(keys) == 0 {
		return 0, errors.New("memrecall: 缺 user_id 或 keys")
	}
	if strings.TrimSpace(reason) == "" {
		return 0, errors.New("memrecall: 缺删除理由")
	}
	scope := memoryscopedim.Scope{UserID: userID, SceneID: b.cfg.SceneID, Kind: b.cfg.Kind}
	res, err := b.port.Forget(memorygovernance.ForgetRequest{
		Scope: scope, Keys: keys, Reason: reason, UserID: userID, SceneRef: b.cfg.SceneRef,
	})
	if err != nil {
		return 0, err
	}
	return len(res.Cascade), nil
}

// Expire 清理本 scope 里过期的记忆，返回被清掉的 key。
func (b *Bridge) Expire(userID, reason string) ([]string, error) {
	if b == nil || b.port == nil {
		return nil, errors.New("memrecall: 未装配治理端口")
	}
	if strings.TrimSpace(userID) == "" {
		return nil, errors.New("memrecall: 缺 user_id")
	}
	scope := memoryscopedim.Scope{UserID: userID, SceneID: b.cfg.SceneID, Kind: b.cfg.Kind}
	keys, err := b.port.Expire(scope, b.cfg.SceneRef, userID)
	if err != nil {
		return nil, fmt.Errorf("memrecall: 过期清理失败: %w", err)
	}
	return keys, nil
}
