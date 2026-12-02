package pluginhost

import (
	"sort"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/pluginloader"
)

// 本文件把「装载前的整体一致性」交给底座 pluginloader（A-07）。
//
// 以前这些判定散在 loadOne 里，是**逐项**的：清单里多出一个没工厂的 id，要到轮到它才报；
// 工厂里多出一个清单外的 id，更要等到有人手动 Register 之后才可能被发现。
// 底座的做法是先整体对账——清单顺序、binding 表、运行期可用集合三者必须自洽，
// 不一致直接 CONFIG_FORBIDDEN，一个都不装。fail-closed 应该发生在装载之前，不是装到一半。
func (h *Host) checkLoader() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	bindings := make([]pluginloader.Binding, 0, len(h.entries))
	for _, e := range h.entries {
		bindings = append(bindings, pluginloader.Binding{ID: e.ID, SHA256: e.Digest, Ver: e.Version})
	}
	available := make([]string, 0, len(h.factories))
	for id := range h.factories {
		available = append(available, id)
	}
	sort.Strings(available)

	rep := pluginloader.Load(pluginloader.LoaderInput{
		StartOrder: append([]string{}, h.order...),
		Bindings:   bindings,
		Available:  available,
	})
	if rep.Code == pluginloader.CodeOK {
		return nil
	}
	// 底座的 CONFIG_FORBIDDEN 是个大筐，落到插件面要分清是哪一类：
	//   - available 多出清单外项 → 动态加入，`PLUGIN_RUNTIME_ADD_FORBIDDEN`；
	//   - start_order 项不在 available → 清单声明了但没编进二进制，这是装配缺陷，
	//     用 `PLUGIN_NOT_DECLARED` 比"动态加入"准确（G-12a 也按这个码断言）；
	//   - start_order 项无 binding → 清单自身不自洽，`PLUGIN_MANIFEST_INVALID`。
	code := CodeRuntimeAdd
	switch {
	case strings.Contains(rep.Detail, "不在 available"):
		code = CodeNotDeclared
	case strings.Contains(rep.Detail, "无 binding"):
		code = CodeManifestInvalid
	}
	return codeErr(code, "%s：%s", rep.Code, rep.Detail)
}
