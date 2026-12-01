// Package devcaps 实现「设备能力自举」：Node 在**连 Hub 之前**先在本地弄清
// "我这台设备现在能做什么"，再把结论原样交给既有握手与契约五步。
//
// 结论前置：**自举是"把本地事实说清楚"，不是"给自己加权限"**。能力清单是端侧执行清单
// （《权威方案》§5.3），授权面在 Hub（`effective_caps`/`granted_caps_by_user`）。本包
// 因此只做四件事，一件也不多做：
//
//  1. **取源**：优先用设备能力文件（`-caps <path>`，schema `devcaps/1`）；没有文件时用
//     调用方给的内建默认（当前是 `-tts`/`-act` 派生的三件套）。取值来源进结论（`Report.Source`），
//     不猜、不合并——"文件给了就以文件为准"比"两处拼起来"可复算。
//  2. **对执行体**：**声明必须有执行体撑着**。清单里每一条都要能在本机执行体表里找到
//     对应 id，找不到就丢弃并给出归类原因（`CAPABILITY_NO_EXECUTOR`）。这一条是本包存在
//     的主要理由：宁可少报一条，也不报一条执行不了的能力——后者会让 Hub 的 render plan
//     建立在假事实上（§5.4 决策输入）。
//  3. **形状自检**：逐项走 `capability.Validate`（id 三段式、kind 一致、类型非空、
//     side_effect 三值、executor=node、cost_hint 合法），整份走 `ValidateAll` 查重复 id。
//     形状错是**配置写错**，硬失败（fail-closed）而不是丢弃——半个清单上没有"能跑"这回事。
//  4. **定序定摘要**：`capability.Normalize` 定序后算 `capability_digest`（绑定 node_pub），
//     让"这次交换的是哪一份清单"可离线复算。
//
// 边界：本包不连网、不写链、不持有授权口径、不改字节契约。它产出的清单由 `wire.BuildHello`
// 进 `caps`/`capability_digest`、由 `contract/offer` 进 `node_caps`——**握手与契约的帧序、
// 字段集、判定都不变**，变的只是"清单从哪来"。
package devcaps

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
)

// Schema 是能力文件的 schema 名。它是**本地文件格式**，不进 `hbs/8`、不进 `composition_root`。
const Schema = "devcaps/1"

// Source 说明结论取自哪里；进运行日志与 `Result`，让"这次报的是文件还是默认"可查。
type Source string

const (
	// SourceProfile 表示取自设备能力文件。
	SourceProfile Source = "profile"
	// SourceDefault 表示没有文件，用内建默认（flag 派生）。
	SourceDefault Source = "default"
)

// 丢弃原因（归类码，不进 `hbs/8`）。
const (
	// ReasonNoExecutor：本机没有执行该能力的执行体——声明它就是报假事实。
	ReasonNoExecutor = "CAPABILITY_NO_EXECUTOR"
)

// Profile 是设备能力文件的形态。
//
// 字段与 `node_caps` 一一对应（复用 `capability.Capability`，不另立结构）：文件里写的就是
// 将要在 `contract/offer.node_caps` 里出现的那一份，少了任何一层转写就少了出错的机会。
type Profile struct {
	Schema string `json:"schema"`
	// Device 是给人看的设备名（可选）；不参与判定，只进日志。
	Device       string                  `json:"device,omitempty"`
	Capabilities []capability.Capability `json:"capabilities"`
}

// Drop 是一条被丢弃的声明及原因。
//
// 丢弃**必须留痕**：静默丢弃等于"设备悄悄少了个能力"，排查时无从下手。
type Drop struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// Report 是自举结论：交给握手/契约的清单 + 可复算的摘要 + 取值来源 + 丢弃明细。
type Report struct {
	Source       Source
	Device       string
	Capabilities []capability.Capability
	// Digest 是 `capability_digest`（绑定 node_pub）；与 Hub 侧复算同源同算法。
	Digest  string
	Dropped []Drop
}

// Request 是一次自举的输入。
type Request struct {
	// NodePub 是设备公钥十六进制（摘要的绑定锚点）。
	NodePub string
	// Profile 是能力文件原文；nil/空表示没有文件。
	Profile []byte
	// Defaults 是无文件时使用的内建清单（由调用方按 flag 派生）。
	Defaults []capability.Capability
	// Executors 是本机**执行体**真正能执行的 capability id 列表。
	//
	// 必须来自执行体本身（谁实现谁登记），不能从声明反推——否则"声明什么就能执行什么"，
	// 这条自检就成了空转。
	Executors []string
}

// ErrNoExecutors 表示调用方没给执行体表：这时任何声明都无法验证，只能拒。
//
// 为什么不"当作全都能执行"：那等于把自举降级成"背书一切"，比不做更坏。
var ErrNoExecutors = fmt.Errorf("devcaps: 执行体表为空，无法核对声明")

// ErrProfileSchema 表示文件的 schema 名不符（不猜、不兼容旧名）。
var ErrProfileSchema = fmt.Errorf("devcaps: 文件 schema 必须是 %q", Schema)

// Bootstrap 执行自举：取源 → 形状自检 → 执行体核对 → 去重 → 定序 → 摘要。
//
// 返回值 error 非空时，**清单不可用**，调用方不得继续握手（fail-closed）：
// 形状错、重复 id、执行体表为空、摘要算不出，都属于"这台设备说不清自己能做什么"。
func Bootstrap(r Request) (Report, error) {
	if len(r.Executors) == 0 {
		return Report{}, ErrNoExecutors
	}
	if strings.TrimSpace(r.NodePub) == "" {
		return Report{}, fmt.Errorf("devcaps: 缺 node_pub，清单无法绑定设备身份")
	}
	rep := Report{}
	caps := r.Defaults
	if len(bytes.TrimSpace(r.Profile)) > 0 {
		p, err := parseProfile(r.Profile)
		if err != nil {
			return Report{}, err
		}
		rep.Source, rep.Device, caps = SourceProfile, p.Device, p.Capabilities
	} else {
		rep.Source = SourceDefault
	}

	// 形状自检：任何一条不合格即整份不成立。配置写错时"跳过它继续"只会让
	// 下一个人以为"这条声明本来就多余"。
	for _, c := range caps {
		if err := capability.Validate(c); err != nil {
			return Report{}, fmt.Errorf("devcaps: 能力声明不合法（id=%q）：%w", c.ID, err)
		}
	}

	// 执行体核对：没有执行体的声明丢弃并留痕。
	has := make(map[string]bool, len(r.Executors))
	for _, id := range r.Executors {
		has[strings.TrimSpace(id)] = true
	}
	kept := make([]capability.Capability, 0, len(caps))
	for _, c := range caps {
		if !has[c.ID] {
			rep.Dropped = append(rep.Dropped, Drop{
				ID: c.ID, Reason: ReasonNoExecutor,
				Detail: "本机执行体不支持该 capability（声明了也执行不了）",
			})
			continue
		}
		kept = append(kept, c)
	}

	// 去重：重复 id 是配置错误（同一件事写了两遍，多半想写的是另一件事），硬失败。
	if err := capability.ValidateAll(kept); err != nil {
		return Report{}, fmt.Errorf("devcaps: 清单重复或自相矛盾：%w", err)
	}
	rep.Capabilities = capability.Normalize(kept)
	if rep.Capabilities == nil {
		rep.Capabilities = []capability.Capability{}
	}
	digest, err := capability.Digest(r.NodePub, rep.Capabilities)
	if err != nil {
		return Report{}, fmt.Errorf("devcaps: 摘要算不出：%w", err)
	}
	rep.Digest = digest
	sort.Slice(rep.Dropped, func(i, j int) bool { return rep.Dropped[i].ID < rep.Dropped[j].ID })
	return rep, nil
}

// parseProfile 严格解析能力文件：未知字段即错（拼错的键若被忽略，会变成"能力凭空消失"）。
func parseProfile(raw []byte) (Profile, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p Profile
	if err := dec.Decode(&p); err != nil {
		return Profile{}, fmt.Errorf("devcaps: 能力文件解不开：%w", err)
	}
	if p.Schema != Schema {
		return Profile{}, fmt.Errorf("%w（实得 %q）", ErrProfileSchema, p.Schema)
	}
	return p, nil
}

// IDs 返回清单里的 capability id（已定序），供日志与门禁比对。
func (r Report) IDs() []string {
	out := make([]string, 0, len(r.Capabilities))
	for _, c := range r.Capabilities {
		out = append(out, c.ID)
	}
	return out
}

// DroppedIDs 返回被丢弃的 id（已定序），供日志与门禁比对。
func (r Report) DroppedIDs() []string {
	out := make([]string, 0, len(r.Dropped))
	for _, d := range r.Dropped {
		out = append(out, d.ID)
	}
	return out
}
