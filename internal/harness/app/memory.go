package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memorygovernance"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/hubsvc"
	"github.com/jakylee/hornet-harness-plus/internal/harness/memorystore"
	"github.com/jakylee/hornet-harness-plus/internal/harness/memrecall"
)

// memory.go 是「记忆进回合」的装配面（T-3-005 收口）。
//
// 三件事在这里对齐，缺一件都不算接上：
//  1. 后端：`memorystore` 落在 `<data>/memory/entries.ndjson`；
//  2. 治理：`memorygovernance.Port` 用审计链当 Link——召回落 `memory/recall`、删除落
//     `memory/forget`，审计不可写时端口 fail-closed，回合循环记降级后继续；
//  3. 声明：场景在闭包 `settings_flat["settings.memory.default_recall"]` 里显式说要召回，
//     没写就是 false——默认不召回不是"召回了但不注入"（§17.1）。

// memoryLink 把审计链适配成治理端口要的 `Record(audit.Record) error`。
//
// 为什么要适配：端口只关心"这条记录写没写进去"，而审计封装的 `Append` 返回 (digest, error)，
// 且要求一个 payload 参数。这里 payload 传 nil：记忆事件的载荷由 `memoryscopedim.Event`
// 自己带，重复塞一份只会让同一事实有两个来源。
type memoryLink struct{ log *hubsvc.AuditLog }

func (l memoryLink) Record(rec audit.Record) error {
	if l.log == nil {
		return os.ErrClosed
	}
	_, err := l.log.Append(rec, nil)
	return err
}

// Memory 是一个装配好的记忆单元。
type Memory struct {
	Store    *memorystore.Store
	Port     *memorygovernance.Port
	declared bool
	sceneRef string
}

// openMemory 打开后端并构造治理端口；`declared` 来自场景声明。
func openMemory(dataDir string, log *hubsvc.AuditLog, declared bool, sceneRef string) (*Memory, error) {
	st, err := memorystore.Open(memorystore.PathIn(dataDir))
	if err != nil {
		return nil, err
	}
	port, err := memorygovernance.New(memoryLink{log: log}, memorygovernance.Policy{
		WriterRole:    memorygovernance.WriterHub,
		Inject:        declared,
		DurableRecall: declared,
	}, time.Now, st)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	return &Memory{Store: st, Port: port, declared: declared, sceneRef: sceneRef}, nil
}

// Cognition 返回给回合循环用的召回接线面。
func (m *Memory) Cognition() *memrecall.Bridge {
	if m == nil {
		return memrecall.New(nil, memrecall.Config{})
	}
	return memrecall.New(m.Port, memrecall.Config{
		SceneRef: m.sceneRef, SceneID: m.sceneRef, DefaultRecall: m.declared,
	})
}

// Close 关掉落盘句柄。
func (m *Memory) Close() {
	if m == nil || m.Store == nil {
		return
	}
	_ = m.Store.Close()
}

// memoryDeclared 读闭包里的场景声明 `settings.memory.default_recall`。
//
// 与 toolsAllow 同一条口径：生效值来自闭包（§5.4），装配处不写第二份常量；
// 读不到、类型不对、解析失败一律按「未声明」处理——召回是加法，默认必须是关的。
func memoryDeclared(repo, closureID string) bool {
	raw, err := os.ReadFile(filepath.Join(repo, "dist", closureID, "closure.json"))
	if err != nil {
		return false
	}
	var cl struct {
		Effective struct {
			SettingsFlat map[string]any `json:"settings_flat"`
		} `json:"effective"`
	}
	if err := json.Unmarshal(raw, &cl); err != nil {
		return false
	}
	switch v := cl.Effective.SettingsFlat["settings.memory.default_recall"].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	default:
		return false
	}
}
