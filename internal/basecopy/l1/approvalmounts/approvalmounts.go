// Package approvalmounts 实现 P7.4 的挂载点分离（《权威方案》§10.4 挂载点分离行）。
//
// 唯一性是**契约与裁决入口**的唯一：任何挂载点都必须经 `approval` 端口请求与回执；
// 挂载点只决定“在哪个动作调用前裁决”，不构成第二条裁决入口。本包只做
// “动作类别 ↔ 挂载点”的映射与核对，裁决本身在 `approvalport`，契约字段在 `approvaldim`。
//
// 反例：为 LLM 调用另造一个 `llm/approve` 裁决点、或让工具动作直接用
// `approval/response` 而不经过 `approvalport.Ask`——前者被本包的映射拒绝，
// 后者被端口拒绝（见 `approvalport.Resolve` 的 `REQUEST_NOT_ASKED`）。
package approvalmounts

import (
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvaldim"
)

// Kind 是动作类别，取值与 §10.4 的挂载点一一对应（不新增类别）。
type Kind string

const (
	KindTool    Kind = "tool"
	KindLLM     Kind = "llm"
	KindMemory  Kind = "memory"
	KindBudget  Kind = "budget"
	KindReflect Kind = "reflect"
	KindActuate Kind = "actuate"
	KindTrace   Kind = "trace"
)

// kindMount 是类别到挂载点的固定映射；挂载点字面量只取自 `approvaldim`，不在此复写。
var kindMount = map[Kind]string{
	KindTool:    approvaldim.MountToolsPreExecute,
	KindLLM:     approvaldim.MountLLMPreCall,
	KindMemory:  approvaldim.MountMemoryPreCall,
	KindBudget:  approvaldim.MountBudgetPreCall,
	KindReflect: approvaldim.MountReflectEscalate,
	KindActuate: approvaldim.MountActuatePreExecute,
	KindTrace:   approvaldim.MountTracePreCall,
}

// Kinds 返回全部类别（顺序与 `approvaldim.Mounts` 一致，供门禁逐点核对）。
func Kinds() []Kind {
	return []Kind{KindTool, KindLLM, KindMemory, KindBudget, KindReflect, KindActuate, KindTrace}
}

// Mount 返回类别对应的挂载点。
func Mount(k Kind) (string, bool) {
	m, ok := kindMount[k]
	return m, ok
}

// KindOf 返回挂载点对应的类别。
func KindOf(mount string) (Kind, bool) {
	for _, k := range Kinds() {
		if kindMount[k] == mount {
			return k, true
		}
	}
	return "", false
}

// Check 核对“该类别只能挂自己的挂载点”。类别或挂载点越域、或类别与挂载点错配，
// 一律按请求形态拒绝（错配的挂载点等于给该动作开第二条入口）。
func Check(k Kind, mount string) error {
	if _, ok := kindMount[k]; !ok {
		return &approvaldim.Error{Code: "PROTO_BAD_REQUEST", Detail: "UNKNOWN_ACTION_KIND", Msg: string(k)}
	}
	want, _ := kindMount[k]
	if mount != want {
		return &approvaldim.Error{Code: "PROTO_BAD_REQUEST", Detail: "MOUNT_KIND_MISMATCH",
			Msg: "kind=" + string(k) + " mount=" + mount + " want=" + want}
	}
	return nil
}

// ReflectNeedsApproval 判断反思是否该走 `reflect/escalate`：反思本身无副作用、不调工具，
// 不产生常规审批请求；仅当 claim 为 `severity:high` **且**要求人工确认时才升级（§10.4 末段）。
func ReflectNeedsApproval(severity string, humanConfirm bool) bool {
	return humanConfirm && severity == "high"
}
