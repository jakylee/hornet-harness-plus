package main

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memorygovernance"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memoryscopedim"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/hubsvc"
	"github.com/jakylee/hornet-harness-plus/internal/harness/memorystore"
	"github.com/jakylee/hornet-harness-plus/internal/harness/memrecall"
)

// realLink 把真实的审计链接成治理端口的 Link——与 `app.memoryLink` 同一形状，
// 但这里是门禁侧独立实现：门禁不复用产品代码的适配器，才能证明"端口与审计链"本身的契约。
type realLink struct{ log *hubsvc.AuditLog }

func (l realLink) Record(rec audit.Record) error {
	_, err := l.log.Append(rec, nil)
	return err
}

// checkRecallEndToEnd 断言「写入 → 召回 → 审计链出现事件」这条真链路：
// 后端是 `memorystore`、治理是 `memorygovernance.Port`、审计是 `hubsvc` 的真实链，
// 中间没有替身。缺的只是回合循环那一跳（由底座既有代码承担）。
func checkRecallEndToEnd(dir string) {
	t := &testingT{name: "召回端到端"}
	auditPath := filepath.Join(dir, "e2e", "audit.ndjson")
	if err := os.MkdirAll(filepath.Dir(auditPath), 0o700); err != nil {
		t.fail("建审计目录失败：" + err.Error())
	}
	log, err := hubsvc.OpenAudit(auditPath, audit.ProfileStandard)
	if err != nil {
		t.fail("打开真实审计链失败：" + err.Error())
	}
	st, err := memorystore.Open(memorystore.PathIn(filepath.Join(dir, "e2e")))
	if err != nil {
		t.fail("打开记忆库失败：" + err.Error())
	}
	defer st.Close()
	port, err := memorygovernance.New(realLink{log: log}, memorygovernance.Policy{
		WriterRole: memorygovernance.WriterHub, Inject: true, DurableRecall: true,
	}, time.Now, st)
	if err != nil {
		t.fail("构造治理端口失败：" + err.Error())
	}
	scope := memoryscopedim.Scope{UserID: "u1", SceneID: "cl-e2e", Kind: memoryscopedim.KindDurable}
	digest, err := port.Write(memorygovernance.WriteRequest{
		Scope: scope, Key: "e2e.1", Body: []byte("桐油 三桶 备件"), UserID: "u1",
		Reason: "explicit", SceneRef: "cl-e2e",
	})
	if err != nil {
		t.fail("写入失败：" + err.Error())
	}

	bridge := memrecall.New(port, memrecall.Config{SceneRef: "cl-e2e", SceneID: "cl-e2e", DefaultRecall: true})
	hits, err := bridge.Recall("u1", "cl-e2e", "桐油")
	if err != nil {
		t.fail("召回失败：" + err.Error())
	}
	if len(hits) != 1 || hits[0] != digest {
		t.fail("召回摘要与写入摘要不一致：" + strings.Join(hits, ",") + " vs " + digest)
	}

	// 审计链只存"载荷摘要"，不存载荷正文——所以这里能证明的是两件事：
	//   1. `memory/recall` 事件确实落到了链上（不是内存里的幻觉）；
	//   2. 该事件的 `payload_digest` 非空，即事件带载荷（命中摘要就在载荷里）。
	// 命中摘要本身由上面 `hits[0] == digest` 证明，两个判决合起来才是完整口径。
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.fail("读审计链失败：" + err.Error())
	}
	if !strings.Contains(string(raw), "memory/recall") {
		t.fail("审计链缺 memory/recall 事件")
	}
	var recallRec audit.Record
	found := false
	for _, rec := range port.Records() {
		if rec.Type == "memory/recall" {
			recallRec, found = rec, true
		}
	}
	if !found {
		t.fail("治理端口没有产出 memory/recall 记录")
	}
	if strings.TrimSpace(recallRec.PayloadDigest) == "" {
		t.fail("memory/recall 记录的载荷摘要为空（事件没有带载荷）")
	}
	if log.Degraded() {
		t.fail("审计链降级：召回事件没有真正落盘")
	}
}
