// Package approvalqueue 是 P15.2 的审批**文件队列**：Hub 写请求、管理面（`hornetctl approve`）写回执。
//
// 为什么用文件而不是端口：Hub 与审批人之间是异步的人机交互，审批人可能在不同进程、不同机器、
// 不同时间点操作；文件队列让"请求已发出"和"结论已给出"都能被第三方观察与复算，且不新开
// 对外管理端口（S24 管理面形态未拍板，此处不预设 gRPC/HTTP）。
//
// 三件事只在这里定义：
//  1. 队列目录与文件命名（`approvals/requests/<id>.json`、`approvals/decisions/<id>.json`）；
//  2. 回执的规范化字节串（签名与验签的唯一输入，改口径即改签名域）；
//  3. 回执签名把"谁批的"钉在字节上——Hub 只信能验通 `approvers.ndjson` 里公钥的回执。
//
// 反例：Hub 直接读 `decisions/*.json` 就执行。这等于"谁能写文件谁就能批准"；本包要求回执
// 必须带签名，且 Hub 侧按注册公钥验，签不出就按 `APPROVAL_REF_INVALID` 拒绝。
package approvalqueue

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 队列目录（相对数据目录）。
const (
	DirRequests  = "approvals/requests"
	DirDecisions = "approvals/decisions"
	// ApproversFile 是审批人公钥注册表（`<data>/approvers.ndjson`），一行一个。
	ApproversFile = "approvers.ndjson"
	// sigDomain 是回执签名域；改动即视为口径变更（需同批更新 §10.4 说明与门禁）。
	sigDomain = "hbs/8|approval|decision|"
)

// Request 是写入队列的待裁决请求（字段与 `approvaldim.Request` 的契约子集一致）。
type Request struct {
	RequestID    string    `json:"request_id"`
	TurnID       string    `json:"turn_id"`
	UserID       string    `json:"user_id"`
	Mount        string    `json:"mount"`
	Method       string    `json:"method"`
	ParamsDigest string    `json:"params_digest"`
	SideEffect   string    `json:"side_effect"`
	Reason       string    `json:"reason"`
	CreatedAt    time.Time `json:"created_at"`
	Deadline     time.Time `json:"deadline"`
}

// Decision 是审批人写入的回执。`Sig` 覆盖请求号/结论/审批人/裁决时刻四字段。
type Decision struct {
	RequestID string    `json:"request_id"`
	Decision  string    `json:"decision"`
	Approver  string    `json:"approver"`
	DecidedAt time.Time `json:"decided_at"`
	Sig       string    `json:"sig"`
}

// Approver 是注册表里的一行：审批人名字与公钥（hex）。
type Approver struct {
	Name string `json:"name"`
	Pub  string `json:"pub"`
}

// RequestPath / DecisionPath 是队列文件的唯一命名处。
func RequestPath(root, id string) string  { return filepath.Join(root, DirRequests, id+".json") }
func DecisionPath(root, id string) string { return filepath.Join(root, DirDecisions, id+".json") }

// WriteRequest 把请求落盘（父目录自动建；先写临时文件再 rename，读到半截不会当成有效请求）。
func WriteRequest(root string, r Request) error {
	return writeAtomic(RequestPath(root, r.RequestID), r)
}

// ReadRequest 读一条请求；不存在即返回错误。
func ReadRequest(root, id string) (Request, error) {
	var r Request
	err := readJSON(RequestPath(root, id), &r)
	return r, err
}

// WriteDecision 落回执（同上，原子写）。
func WriteDecision(root string, d Decision) error {
	if d.RequestID == "" {
		return fmt.Errorf("approvalqueue: 回执缺 request_id")
	}
	return writeAtomic(DecisionPath(root, d.RequestID), d)
}

// ReadDecision 读一条回执；不存在即返回错误。
func ReadDecision(root, id string) (Decision, error) {
	var d Decision
	err := readJSON(DecisionPath(root, id), &d)
	return d, err
}

// Pending 列出仍在等待回执的请求号（有请求文件、无回执文件），按号排序。
func Pending(root string) []string {
	entries, err := os.ReadDir(filepath.Join(root, DirRequests))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if _, err := os.Stat(DecisionPath(root, id)); err == nil {
			continue
		}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Canonical 是回执签名的唯一输入：域标签 + 四字段，`decided_at` 取 Unix 纳秒。
// 不把 `sig` 自身纳入（自指），也不纳入请求正文（请求号已足以定位）。
func Canonical(d Decision) []byte {
	return []byte(sigDomain + d.RequestID + "|" + d.Decision + "|" + d.Approver + "|" +
		strconv.FormatInt(d.DecidedAt.UTC().UnixNano(), 10))
}

// Sign 用审批人私钥签回执，返回 `ed25519:<hex>`。
func Sign(priv ed25519.PrivateKey, d Decision) string {
	sum := ed25519.Sign(priv, Canonical(d))
	return "ed25519:" + hex.EncodeToString(sum)
}

// Verify 用审批人公钥验回执签名；`sig` 形态不对或验不通一律 false。
func Verify(pub ed25519.PublicKey, d Decision) bool {
	if len(pub) != ed25519.PublicKeySize || !strings.HasPrefix(d.Sig, "ed25519:") {
		return false
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(d.Sig, "ed25519:"))
	if err != nil || len(raw) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, Canonical(d), raw)
}

// LoadApprovers 读审批人注册表；文件缺失返回空表（调用方按 fail-closed 处理：没公钥就不能批）。
func LoadApprovers(path string) (map[string]ed25519.PublicKey, error) {
	out := map[string]ed25519.PublicKey{}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, fmt.Errorf("approvalqueue: 审批人注册表不可读：%w", err)
	}
	for i, ln := range strings.Split(string(b), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var a Approver
		if err := json.Unmarshal([]byte(ln), &a); err != nil {
			return nil, fmt.Errorf("approvalqueue: 注册表第 %d 行不可解：%w", i+1, err)
		}
		raw, err := hex.DecodeString(a.Pub)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("approvalqueue: 注册表第 %d 行公钥形态不对", i+1)
		}
		out[a.Name] = ed25519.PublicKey(raw)
	}
	return out, nil
}

// AddApprover 把一行公钥追加进注册表（同名即覆盖语义：先删旧行再追加）。
// 由管理面在生成审批人密钥时调用；Hub 每次验签都重读，故无需重启。
func AddApprover(path string, a Approver) error {
	if a.Name == "" || a.Pub == "" {
		return fmt.Errorf("approvalqueue: 审批人缺名字或公钥")
	}
	var keep []string
	if b, err := os.ReadFile(path); err == nil {
		for _, ln := range strings.Split(string(b), "\n") {
			if strings.TrimSpace(ln) == "" {
				continue
			}
			var old Approver
			if json.Unmarshal([]byte(ln), &old) == nil && old.Name == a.Name {
				continue
			}
			keep = append(keep, ln)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("approvalqueue: 注册表不可读：%w", err)
	}
	line, err := json.Marshal(a)
	if err != nil {
		return err
	}
	keep = append(keep, string(line))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strings.Join(keep, "\n")+"\n"), 0o600)
}

// ParamsDigest 是动作参数的摘要入口（`actuate` 的 params_digest 取它）。
// 覆盖回合号、动作号与派发载荷摘要：换动作或换载荷都会让已批的结论失效。
func ParamsDigest(turnID, actionID, payloadRef string) string {
	body := sigDomain + "act|" + turnID + "|" + actionID + "|" + payloadRef
	sum := sha256.Sum256([]byte(body))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func writeAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
