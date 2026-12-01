// G-12 extension 门禁（阶段 3）。
//
// 当前实施范围：子判据 G-12c「长期记忆」。G-12a（插件）与 G-12b（Web）仍是 planned，
// 本工具对未实施子判据显式打印 SKIP 并以 0 退出——**不假装通过**，由注册表里的 status 说明。
//
// G-12c 的三条判据在本工具里逐条落到真实调用，不做"读代码下结论"：
//  1. scope / 保留 / forget cascade：写→召回→级联删→回读零残留；
//  2. durable 后端经 memory* 治理端口落事件：所有写/召回/删除都产 `memory/*` 审计记录，
//     审计失败时召回必须 fail-closed（没有任何命中离开端口）；
//  3. 无第二召回协议：`internal/harness` 下不得出现第二套召回入口（不得引 `llmprecall`、
//     不得自建 `Recall(` 方法），召回只能经治理端口。
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memorygovernance"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memoryscopedim"
	"github.com/jakylee/hornet-harness-plus/internal/harness/memorystore"
)

func main() {
	repo, err := os.Getwd()
	if err != nil {
		fail("取当前目录失败：" + err.Error())
	}
	if len(os.Args) > 1 && os.Args[1] != "" {
		repo = os.Args[1]
	}
	tmp, err := os.MkdirTemp("", "g12c-")
	if err != nil {
		fail("建临时目录失败：" + err.Error())
	}
	defer os.RemoveAll(tmp)

	checkScopeForget(tmp)
	checkEventsAndFailClosed(tmp)
	checkDurableRestart(tmp)
	checkNoSecondRecall(repo)
	checkPlugins(tmp)
	checkRecallEndToEnd(tmp)
	checkWebConsole()
	checkWiring(repo)
	fmt.Println("G-12 接线：通过（允许面/可见面来自闭包、声明自相矛盾即拒启、超阈值上下文真外置）")
	fmt.Println("G-12b Web 控制台：通过（loopback / token / Origin / 无写面）")
	fmt.Println("G-12c 召回端到端：通过（写入 → 召回 → 真实审计链出现命中摘要）")
	fmt.Println("G-12a 插件：通过（构建期清单与签名、固定顺序、账本链、禁运行期加入）")

	fmt.Println("G-12c 长期记忆：通过（scope/cascade、事件与 fail-closed、durable 重启、单一召回协议）")

}

// memLog 是审计链的最小替身：锚定真实 `audit.Record` 形态，只记不链。
type memLog struct {
	recs []audit.Record
	fail bool
}

func (l *memLog) Record(r audit.Record) error {
	if l.fail {
		return errors.New("audit 不可写（门禁注入）")
	}
	l.recs = append(l.recs, r)
	return nil
}

func (l *memLog) types() []string {
	out := make([]string, 0, len(l.recs))
	for _, r := range l.recs {
		out = append(out, r.Type)
	}
	return out
}

func (l *memLog) has(typ string) bool {
	for _, r := range l.recs {
		if r.Type == typ {
			return true
		}
	}
	return false
}

func newPort(t *testingT, dir string, log *memLog) (*memorygovernance.Port, *memorystore.Store) {
	t.Helper()
	st, err := memorystore.Open(memorystore.PathIn(dir))
	if err != nil {
		t.fatal("打开记忆库失败：" + err.Error())
	}
	port, err := memorygovernance.New(log, memorygovernance.Policy{
		WriterRole:    memorygovernance.WriterHub,
		Inject:        true,
		DurableRecall: true,
	}, func() time.Time { return time.Now() }, st)
	if err != nil {
		t.fatal("构造治理端口失败：" + err.Error())
	}
	return port, st
}

// checkScopeForget：写→召回→级联删除→零残留；并验证缺 reason 的 forget 不产生删除。
func checkScopeForget(dir string) {
	t := &testingT{name: "scope/cascade"}
	log := &memLog{}
	port, st := newPort(t, dir, log)
	defer st.Close()

	scope := memoryscopedim.Scope{UserID: "u1", SceneID: "scene-a", Kind: "durable"}
	digest, err := port.Write(memorygovernance.WriteRequest{
		Scope: scope, Key: "k1", Body: []byte("alpha beta"), UserID: "u1",
		Reason: "explicit", SceneRef: "scene-ref-a",
	})
	if err != nil || !strings.HasPrefix(digest, "sha256:") {
		t.fail("写入未返回摘要：" + errText(err))
	}
	if got := st.Count(memoryscopedim.Scope{UserID: "u1"}); got != 1 {
		t.fail(fmt.Sprintf("写入后 Count=%d，应为 1", got))
	}

	hits, err := port.Recall(memorygovernance.RecallRequest{
		Scope: reqScope(scope, "u1"), Query: "beta", Requester: "u1",
		SceneRef: "scene-ref-a", SceneID: "scene-a",
	})
	if err != nil || len(hits) != 1 || hits[0].Key != "k1" {
		t.fail(fmt.Sprintf("召回结果不符：err=%v hits=%d", err, len(hits)))
	}

	// 跨用户：不是"报错后放行"，而是空结果。
	cross, err := port.Recall(memorygovernance.RecallRequest{
		Scope: reqScope(scope, "u2"), Query: "beta", Requester: "u2",
		SceneRef: "scene-ref-a", SceneID: "scene-a",
	})
	if err != nil || len(cross) != 0 {
		t.fail(fmt.Sprintf("跨用户召回应返回空：err=%v hits=%d", err, len(cross)))
	}

	// 缺 reason 的 forget 必须先报错、不删。
	if _, err := port.Forget(memorygovernance.ForgetRequest{
		Scope: scope, Keys: []string{"k1"}, UserID: "u1", SceneRef: "scene-ref-a",
	}); err == nil {
		t.fail("缺 reason 的 forget 未被拒")
	}
	if got := st.Count(memoryscopedim.Scope{UserID: "u1"}); got != 1 {
		t.fail("缺 reason 的 forget 产生了删除动作")
	}

	res, err := port.Forget(memorygovernance.ForgetRequest{
		Scope: scope, Keys: []string{"k1"}, Reason: "user_request", UserID: "u1",
		SceneRef: "scene-ref-a",
	})
	if err != nil {
		t.fail("合法 forget 失败：" + err.Error())
	}
	if res.Residual != 0 {
		t.fail(fmt.Sprintf("级联删除残留 %d，应为 0", res.Residual))
	}
	if len(res.Cascade) == 0 || res.Cascade[0] != memorystore.ID {
		t.fail(fmt.Sprintf("级联清单未含后端 %s：%v", memorystore.ID, res.Cascade))
	}
	if got := st.Count(memoryscopedim.Scope{UserID: "u1"}); got != 0 {
		t.fail(fmt.Sprintf("删除后 Count=%d，应为 0", got))
	}
}

// checkEventsAndFailClosed：三类事件都要落；审计不可写时召回必须空且报错。
func checkEventsAndFailClosed(dir string) {
	t := &testingT{name: "events/fail-closed"}
	log := &memLog{}
	port, st := newPort(t, filepath.Join(dir, "ev"), log)
	defer st.Close()

	scope := memoryscopedim.Scope{UserID: "u1", SceneID: "scene-b", Kind: "durable"}
	if _, err := port.Write(memorygovernance.WriteRequest{
		Scope: scope, Key: "k2", Body: []byte("gamma"), UserID: "u1",
		Reason: "explicit", SceneRef: "scene-ref-b",
	}); err != nil {
		t.fail("写入失败：" + err.Error())
	}
	if _, err := port.Recall(memorygovernance.RecallRequest{
		Scope: reqScope(scope, "u1"), Query: "gamma", Requester: "u1",
		SceneRef: "scene-ref-b", SceneID: "scene-b",
	}); err != nil {
		t.fail("召回失败：" + err.Error())
	}
	if _, err := port.Forget(memorygovernance.ForgetRequest{
		Scope: scope, Keys: []string{"k2"}, Reason: "user_request", UserID: "u1",
		SceneRef: "scene-ref-b",
	}); err != nil {
		t.fail("删除失败：" + err.Error())
	}
	for _, typ := range []string{"memory/write", "memory/recall", "memory/forget"} {
		if !log.has(typ) {
			t.fail("缺审计事件 " + typ + "，实得 " + strings.Join(log.types(), ","))
		}
	}

	// 审计降级：命中不得离开端口。
	log.fail = true
	hits, err := port.Recall(memorygovernance.RecallRequest{
		Scope: reqScope(scope, "u1"), Query: "gamma", Requester: "u1",
		SceneRef: "scene-ref-b", SceneID: "scene-b",
	})
	if err == nil {
		t.fail("审计不可写时召回未报错")
	}
	if len(hits) != 0 {
		t.fail(fmt.Sprintf("审计不可写仍返回了 %d 条命中", len(hits)))
	}
}

// checkDurableRestart：关库重开后条目仍在（durable 的定义），并核对行数确实重放。
func checkDurableRestart(dir string) {
	t := &testingT{name: "durable-restart"}
	path := memorystore.PathIn(filepath.Join(dir, "rs"))
	log := &memLog{}
	port, st := newPort(t, filepath.Join(dir, "rs"), log)

	scope := memoryscopedim.Scope{UserID: "u1", SceneID: "scene-c", Kind: "durable"}
	if _, err := port.Write(memorygovernance.WriteRequest{
		Scope: scope, Key: "k3", Body: []byte("delta"), UserID: "u1",
		Reason: "explicit", SceneRef: "scene-ref-c",
	}); err != nil {
		t.fail("写入失败：" + err.Error())
	}
	before := st.Lines()
	if err := st.Close(); err != nil {
		t.fail("关库失败：" + err.Error())
	}
	if before == 0 {
		t.fail("写入后行数为 0")
	}

	reopened, err := memorystore.Open(path)
	if err != nil {
		t.fail("重开失败：" + err.Error())
	}
	defer reopened.Close()
	if got := reopened.Count(memoryscopedim.Scope{UserID: "u1"}); got != 1 {
		t.fail(fmt.Sprintf("重开后 Count=%d，应为 1（durable 未生效）", got))
	}
	if reopened.Lines() != before {
		t.fail(fmt.Sprintf("重放行数 %d 与写入后 %d 不一致", reopened.Lines(), before))
	}

	// 保留期：过期条目必须被 Expire 清掉，且 Count 归零。
	log2 := &memLog{}
	port2, st2 := newPort(t, filepath.Join(dir, "ttl"), log2)
	defer st2.Close()
	if _, err := port2.Write(memorygovernance.WriteRequest{
		Scope: memoryscopedim.Scope{UserID: "u1", SceneID: "scene-d", Kind: "durable"}, Key: "k4",
		Body: []byte("epsilon"), UserID: "u1", Reason: "explicit",
		SceneRef: "scene-ref-d", TTL: time.Millisecond,
	}); err != nil {
		t.fail("带 TTL 写入失败：" + err.Error())
	}
	time.Sleep(5 * time.Millisecond)
	expired, err := port2.Expire(memoryscopedim.Scope{UserID: "u1", SceneID: "scene-d", Kind: "durable"}, "scene-ref-d", "u1")
	if err != nil || len(expired) != 1 {
		t.fail(fmt.Sprintf("过期清理结果不符：err=%v keys=%d", err, len(expired)))
	}
	if got := st2.Count(memoryscopedim.Scope{UserID: "u1"}); got != 0 {
		t.fail(fmt.Sprintf("过期后 Count=%d，应为 0", got))
	}
}

// checkNoSecondRecall：召回入口只能有治理端口一处。
func checkNoSecondRecall(repo string) {
	t := &testingT{name: "single-recall-protocol"}
	root := filepath.Join(repo, "internal", "harness")
	var gateLines []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") {
			return err
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		s := string(body)
		if strings.Contains(s, "llmprecall") {
			gateLines = append(gateLines, p+" 引用了 llmprecall")
		}
		if strings.Contains(s, ") Recall(") || strings.Contains(s, ") RecallContext(") {
			// 唯一允许的 Recalls 是 `memrecall` 这个**适配到治理端口**的实现：
			// 它自己不含召回算法，只把 `Port.Recall` 翻成端口要求的形状。
			// 判定看两点：路径在 memrecall 下，且确实引用了治理端口类型。
			allowed := strings.Contains(p, "memrecall") && strings.Contains(s, "memorygovernance.")
			if !allowed {
				gateLines = append(gateLines, p+" 自建了 Recall 入口")
			}
		}
		return nil
	})
	if err != nil {
		t.fail("扫描 internal/harness 失败：" + err.Error())
	}
	if len(gateLines) > 0 {
		t.fail("发现第二召回协议：" + strings.Join(gateLines, "；"))
	}
}

func errText(err error) string {
	if err == nil {
		return "nil"
	}
	return err.Error()
}

// testingT 是极简断言器：门禁失败即整条判据红，不需要 go test。
type testingT struct{ name string }

func (t *testingT) Helper() {}

func (t *testingT) fatal(msg string) {
	fail("[" + t.name + "] " + msg)
}

func (t *testingT) fail(msg string) {
	fail("[" + t.name + "] " + msg)
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "G-12c 失败："+msg)
	os.Exit(1)
}

// reqScope 派生召回 scope：把当前用户写进 scope（跨用户隔离由治理端口比对 Requester 与 scope.UserID）。
func reqScope(base memoryscopedim.Scope, user string) memoryscopedim.Scope {
	base.UserID = user
	return base
}
