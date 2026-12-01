// Package factlayers 实现《权威方案》§4.1–§4.2 的两层事实源：
// 部署事实（闭包 + 场景包声明，只读）与运行事实（Hub 单写 append-only 事件流）。
//
// 边界（P5.1 出口条件）：
//   - 分储：两层各有独立摘要，部署事实摘要不随运行事件变化，运行事实摘要不含部署字段；
//   - 运行期禁改：`Seal()` 之后的部署事实任何变更一律 `FACT_LAYER_READONLY`；
//   - 单写者：运行事实只接受同一个 writer 句柄的 append，第二个 writer 即
//     `FACT_SECOND_WRITER`（P5.2 在此之上展开会话级锁与 group commit）；
//   - 均可哈希：两层摘要都由 JCS + 域标签给出，可复算、可测试。
//
// 摘要口径（本包定义，A/B 双侧同源）：
//
//	deploy_digest  = SHA256("hbs/8|facts|deploy|"  ‖ JCS({closure_id, composition_root, scene_digest, lock_digest}))
//	event_hash     = SHA256("hbs/8|event|"          ‖ JCS({seq, epoch, type, scene_ref, user_id, payload_digest, prev_hash}))
//	genesis_hash   = SHA256("hbs/8|event|genesis")
//	runtime_digest = SHA256("hbs/8|facts|runtime|" ‖ JCS({count, last_seq, last_hash, epoch}))
//
// 运行事实摘要只覆盖链头与计数，不重算全链：判据是“链头一致 + 计数一致”，
// 全链逐条摘要留给审计链（L3），避免把两层事实混成一条哈希。
package factlayers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/eventchain"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 判定码。前三个是本包新增事实源码，其余复用已冻结的协议/配置码。
const (
	CodeOK            = "OK"
	CodeReadOnly      = "FACT_LAYER_READONLY"
	CodeSecondWriter  = "FACT_SECOND_WRITER"
	CodeChainBreak    = "FACT_CHAIN_BREAK"
	CodeConfigInvalid = "CONFIG_INVALID"
	CodeBadRequest    = "PROTO_BAD_REQUEST"
)

// 归因模式（§13.1 保留窗口分级）。
const (
	ModeItemized  = "itemized"
	ModeAggregate = "aggregate"
)

// 归因证据类别：窗口内逐项，窗口外走摘要 + 审计链 + 进化账本。
var (
	evidenceItemized = []string{"closure_snapshot", "settings_effective", "visible_caps", "memory_hits", "metering"}
	evidenceAggreg   = []string{"event_summary", "audit_chain_digest", "evolution_ledger"}
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Error 是带判定码的拒绝；调用方按码判定，不看文案。
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// CodeOf 取错误里的判定码；非本包错误返回空串。
func CodeOf(err error) string {
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	return ""
}

// Deployment 是部署事实的可哈希投影（§4.2：可归约——只保留结果与来源列表）。
type Deployment struct {
	ClosureID       string `json:"closure_id"`
	CompositionRoot string `json:"composition_root"`
	SceneDigest     string `json:"scene_digest"`
	LockDigest      string `json:"lock_digest"`
}

// NewDeployment 校验并返回部署事实；字段缺失或不是 `sha256:` 摘要即拒绝。
func NewDeployment(d Deployment) (Deployment, error) {
	if strings.TrimSpace(d.ClosureID) == "" {
		return Deployment{}, errf(CodeConfigInvalid, "closure_id 不能为空")
	}
	for name, v := range map[string]string{
		"composition_root": d.CompositionRoot,
		"scene_digest":     d.SceneDigest,
		"lock_digest":      d.LockDigest,
	} {
		if !digestPattern.MatchString(v) {
			return Deployment{}, errf(CodeConfigInvalid, "%s 必须是 sha256: 摘要，实得 %q", name, v)
		}
	}
	return d, nil
}

// toMap 把部署事实转成 JCS 可处理的字面量结构（`jcs` 只认 `map[string]any`
// 这类 JSON 原生形态，不认 Go 结构体，避免两套序列化口径）。
func (d Deployment) toMap() map[string]any {
	return map[string]any{
		"closure_id":       d.ClosureID,
		"composition_root": d.CompositionRoot,
		"scene_digest":     d.SceneDigest,
		"lock_digest":      d.LockDigest,
	}
}

// Digest 是部署事实唯一摘要；运行事件不参与。
func (d Deployment) Digest() string {
	body, err := jcs.Canonicalize(d.toMap())
	if err != nil {
		// 结构固定为四个字符串字段，规范化不可能失败；失败即实现错误。
		return ""
	}
	return domainDigest("hbs/8|facts|deploy|", body)
}

// Mutation 是一次部署事实收紧（组合收紧 / 安装期替换）；只允许改四个摘要字段。
type Mutation struct {
	Key string `json:"key"`
	To  string `json:"to"`
}

var mutableKeys = map[string]bool{
	"closure_id":       true,
	"composition_root": true,
	"scene_digest":     true,
	"lock_digest":      true,
}

// Apply 在**未封存**状态把收紧结果写回部署事实；封存后调用返回
// `FACT_LAYER_READONLY`（运行期禁改，§4.2 不可变性）。
func (d Deployment) Apply(m Mutation) (Deployment, error) {
	if !mutableKeys[m.Key] {
		return d, errf(CodeConfigInvalid, "部署事实无此字段 %q", m.Key)
	}
	if m.Key == "closure_id" {
		if strings.TrimSpace(m.To) == "" {
			return d, errf(CodeConfigInvalid, "closure_id 不能为空")
		}
		d.ClosureID = m.To
		return d, nil
	}
	if !digestPattern.MatchString(m.To) {
		return d, errf(CodeConfigInvalid, "%s 必须是 sha256: 摘要，实得 %q", m.Key, m.To)
	}
	switch m.Key {
	case "composition_root":
		d.CompositionRoot = m.To
	case "scene_digest":
		d.SceneDigest = m.To
	case "lock_digest":
		d.LockDigest = m.To
	}
	return d, nil
}

// Event 是一条运行事实（会话事件）；字段集对齐 §4.1 的
// `seq / epoch / prev_hash / scene_ref / user_id`，外加类型与载荷摘要。
type Event struct {
	Seq           uint64 `json:"seq"`
	Epoch         uint64 `json:"epoch"`
	Type          string `json:"type"`
	SceneRef      string `json:"scene_ref"`
	UserID        string `json:"user_id"`
	PayloadDigest string `json:"payload_digest,omitempty"`
	PrevHash      string `json:"prev_hash"`
}

// toMap 转成 JCS 可处理结构；`seq`/`epoch` 以 float64 参与（<= 2^53 精确）。
func (e Event) toMap() map[string]any {
	m := map[string]any{
		"seq":       float64(e.Seq),
		"epoch":     float64(e.Epoch),
		"type":      e.Type,
		"scene_ref": e.SceneRef,
		"user_id":   e.UserID,
		"prev_hash": e.PrevHash,
	}
	if e.PayloadDigest != "" {
		m["payload_digest"] = e.PayloadDigest
	}
	return m
}

// Hash 是该事件进入链后的摘要，作为下一条的 `prev_hash`。
func (e Event) Hash() string {
	body, err := jcs.Canonicalize(e.toMap())
	if err != nil {
		return ""
	}
	return domainDigest("hbs/8|event|", body)
}

// GenesisHash 是空链的 `prev_hash`；权威定义在 `eventchain`，本包只转出，
// 避免同一常量两处各写一遍（P5.2 起链代数收敛到 `eventchain`）。
func GenesisHash() string { return eventchain.GenesisDigest() }

// head 把链尾投影成 `eventchain.Head`。
func (r *Runtime) head() eventchain.Head {
	if last, ok := r.Last(); ok {
		return eventchain.Head{Seq: last.Seq, Epoch: last.Epoch, Hash: last.Hash()}
	}
	return eventchain.EmptyHead()
}

// ChainHead 暴露链头视图（供 `singlewriter` 等上层取 `seq/epoch/prev_hash`）。
func (r *Runtime) ChainHead() eventchain.Head { return r.head() }

// Writer 是运行事实的唯一写者句柄；零值不可用，必须经 `OpenWriter` 取得。
type Writer struct {
	owner *Runtime
	id    uint64
}

// Runtime 是运行事实（Hub append-only 事件流）。
type Runtime struct {
	events []Event
	writer *Writer
	nextID uint64
}

// NewRuntime 返回空运行事实（空链，`prev_hash` 取 `GenesisHash`）。
func NewRuntime() *Runtime { return &Runtime{} }

// OpenWriter 发放唯一写者句柄；第二次调用返回 `FACT_SECOND_WRITER`。
func (r *Runtime) OpenWriter() (*Writer, error) {
	if r.writer != nil {
		return nil, errf(CodeSecondWriter, "运行事实已有写者，单写者约束下不得再开")
	}
	r.nextID++
	w := &Writer{owner: r, id: r.nextID}
	r.writer = w
	return w, nil
}

// Events 返回事件副本（只读视图）。
func (r *Runtime) Events() []Event { return append([]Event{}, r.events...) }

// Last 返回链尾事件；空链返回 false。
func (r *Runtime) Last() (Event, bool) {
	if len(r.events) == 0 {
		return Event{}, false
	}
	return r.events[len(r.events)-1], true
}

// Append 由写者追加一条事件，按固定顺序校验：句柄 → 必填字段 → 链连续性。
// 链连续性（seq 连续 → epoch 不回退 → prev_hash 相接）由 `eventchain` 判定，
// 本包只负责记录字段与错误码转出——同一条件只有一份实现，A/B 各一份。
func (r *Runtime) Append(w *Writer, e Event) error {
	if w == nil || w.owner != r || r.writer != w {
		return errf(CodeSecondWriter, "append 必须来自当前唯一写者")
	}
	if strings.TrimSpace(e.Type) == "" || strings.TrimSpace(e.SceneRef) == "" {
		return errf(CodeBadRequest, "事件缺 type 或 scene_ref")
	}
	_, _, err := eventchain.Append(r.head(), eventchain.Link{
		Seq:      e.Seq,
		Epoch:    e.Epoch,
		PrevHash: e.PrevHash,
		Hash:     e.Hash(),
	})
	if err != nil {
		if ce, ok := err.(*eventchain.Error); ok {
			return errf(ce.Code, "%s", ce.Detail)
		}
		return errf(CodeChainBreak, "%s", err.Error())
	}
	r.events = append(r.events, e)
	return nil
}

// Digest 是运行事实摘要：只覆盖链头与计数（见包注释）。
func (r *Runtime) Digest() string {
	head := map[string]any{
		"count":     float64(len(r.events)),
		"last_seq":  float64(0),
		"last_hash": GenesisHash(),
		"epoch":     float64(0),
	}
	if last, ok := r.Last(); ok {
		head["last_seq"] = float64(last.Seq)
		head["last_hash"] = last.Hash()
		head["epoch"] = float64(last.Epoch)
	}
	body, err := jcs.Canonicalize(head)
	if err != nil {
		return ""
	}
	return domainDigest("hbs/8|facts|runtime|", body)
}

// Layers 把两层事实绑在一起：部署事实 + 运行事实。
type Layers struct {
	deploy  Deployment
	sealed  bool
	runtime *Runtime
}

// OpenBuild 打开**构建/安装期**的两层事实：此时部署事实可收紧。
func OpenBuild(deploy Deployment) (*Layers, error) {
	d, err := NewDeployment(deploy)
	if err != nil {
		return nil, err
	}
	return &Layers{deploy: d, runtime: NewRuntime()}, nil
}

// OpenRuntime 打开**运行期**的两层事实：部署事实已封存，任何写入即拒。
func OpenRuntime(deploy Deployment) (*Layers, error) {
	l, err := OpenBuild(deploy)
	if err != nil {
		return nil, err
	}
	l.sealed = true
	return l, nil
}

// Seal 把构建期的两层事实转入运行期（切换点只有一次）。
func (l *Layers) Seal() { l.sealed = true }

// Sealed 报告部署事实是否已封存。
func (l *Layers) Sealed() bool { return l.sealed }

// Deployment 返回部署事实。
func (l *Layers) Deployment() Deployment { return l.deploy }

// Runtime 返回运行事实。
func (l *Layers) Runtime() *Runtime { return l.runtime }

// Tighten 收紧部署事实：构建/安装期允许，封存后 `FACT_LAYER_READONLY`。
func (l *Layers) Tighten(m Mutation) (Deployment, error) {
	if l.sealed {
		return l.deploy, errf(CodeReadOnly, "运行期不得修改部署事实（%s）", m.Key)
	}
	d, err := l.deploy.Apply(m)
	if err != nil {
		return l.deploy, err
	}
	l.deploy = d
	return d, nil
}

// DeployDigest / RuntimeDigest 暴露两层摘要，便于审计与门禁分别核对。
func (l *Layers) DeployDigest() string  { return l.deploy.Digest() }
func (l *Layers) RuntimeDigest() string { return l.runtime.Digest() }

// Attribution 是归因判定的结果。
type Attribution struct {
	Mode     string   `json:"mode"`
	Evidence []string `json:"evidence"`
}

// Attribute 按 §13.1 的保留窗口分级给出归因方式：窗口内逐项可归因，
// 窗口外以事件摘要 + 审计链 `digest` + `evolution/ledger` 可证。
//
// 窗口口径为「链头与该事件之间的事件条数 `< window`」：head-seq 恰为窗口边界时
// 已滑出窗口（否则窗口会随链增长无限变宽）。
func Attribute(seq, head uint64, window int) (Attribution, error) {
	if window <= 0 {
		return Attribution{}, errf(CodeConfigInvalid, "保留窗口必须为正，实得 %d", window)
	}
	if head < seq {
		return Attribution{}, errf(CodeBadRequest, "链头 seq=%d 早于目标 seq=%d", head, seq)
	}
	if head-seq < uint64(window) {
		return Attribution{Mode: ModeItemized, Evidence: append([]string{}, evidenceItemized...)}, nil
	}
	return Attribution{Mode: ModeAggregate, Evidence: append([]string{}, evidenceAggreg...)}, nil
}

func domainDigest(tag string, body []byte) string {
	h := sha256.New()
	h.Write([]byte(tag))
	h.Write(body)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
