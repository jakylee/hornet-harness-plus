// Package pluginbuiltin 是编译进二进制的插件集合。
//
// 为什么插件要写在这里而不是散在 app：`pluginhost` 只认「已登记的工厂」，工厂必须随二进制
// 一起编译（Go 侧不加载外部代码）。因此每个插件一个文件、一个 `New*` 构造、一个 `ID()`，
// app 只负责按清单把它们登记进宿主，插件自己知道怎么开、怎么关。
package pluginbuiltin

import (
	"context"
	"os"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memorygovernance"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/hubsvc"
	"github.com/jakylee/hornet-harness-plus/internal/harness/memorystore"
	"github.com/jakylee/hornet-harness-plus/internal/harness/memrecall"
)

// MemoryDurableID 是长期记忆后端插件的清单 id。
const MemoryDurableID = "memory.durable"

// memoryLink 把审计链适配成治理端口的 `Record(audit.Record) error`。
//
// 为什么要适配：端口只问"这条记录写没写进去"，而审计封装的 `Append` 返回 (digest, error)
// 且要一个 payload；这里 payload 传 nil——记忆事件的载荷由 `memoryscopedim.Event` 自带，
// 再塞一份只会让同一事实有两个来源。
type memoryLink struct{ log *hubsvc.AuditLog }

func (l memoryLink) Record(rec audit.Record) error {
	if l.log == nil {
		return os.ErrClosed
	}
	_, err := l.log.Append(rec, nil)
	return err
}

// MemoryDurable 是 `memory.durable` 插件：Load 打开后端与治理端口，Unload 关掉。
type MemoryDurable struct {
	dataDir  string
	log      *hubsvc.AuditLog
	declared bool
	sceneRef string

	store *memorystore.Store
	port  *memorygovernance.Port
}

// NewMemoryDurable 构造插件；`declared` 来自场景声明（`settings.memory.default_recall`）。
func NewMemoryDurable(dataDir string, log *hubsvc.AuditLog, declared bool, sceneRef string) *MemoryDurable {
	return &MemoryDurable{dataDir: dataDir, log: log, declared: declared, sceneRef: sceneRef}
}

// ID 实现 `pluginhost.Plugin`。
func (p *MemoryDurable) ID() string { return MemoryDurableID }

// Load 打开记忆库与治理端口；失败即装载失败（由宿主回滚其余插件）。
func (p *MemoryDurable) Load(context.Context) error {
	st, err := memorystore.Open(memorystore.PathIn(p.dataDir))
	if err != nil {
		return err
	}
	port, err := memorygovernance.New(memoryLink{log: p.log}, memorygovernance.Policy{
		WriterRole:    memorygovernance.WriterHub,
		Inject:        p.declared,
		DurableRecall: p.declared,
	}, time.Now, st)
	if err != nil {
		_ = st.Close()
		return err
	}
	p.store, p.port = st, port
	return nil
}

// Unload 关掉落盘句柄；重复卸载是幂等的。
func (p *MemoryDurable) Unload(context.Context) error {
	if p.store == nil {
		return nil
	}
	err := p.store.Close()
	p.store, p.port = nil, nil
	return err
}

// Bridge 返回给回合循环用的召回接线面；未装载时返回一个"未声明召回"的空桥。
func (p *MemoryDurable) Bridge() *memrecall.Bridge {
	if p == nil || p.port == nil {
		return memrecall.New(nil, memrecall.Config{})
	}
	return memrecall.New(p.port, memrecall.Config{
		SceneRef: p.sceneRef, SceneID: p.sceneRef, DefaultRecall: p.declared,
	})
}
