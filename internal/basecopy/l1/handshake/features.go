package handshake

// `features[]`：hello/welcome 上的可选特性协商字段（`hbs/8` b2，`D-227`）。
//
// 语义三条：① **可选**——缺省即不协商，字节与 `hbs/8` b1 完全相同；
// ② **有序去重**——同一特性重复出现按一次算，顺序保留（JCS 进摘要时顺序有意义）；
// ③ **未知特性忽略**——收到不认识的特性不报错、不生效，只是不启用（向前兼容的唯一通道）。
//
// 这两个函数是定义处的唯一实现：装配方只经它们置/读该键，避免各处手拼 map 写出
// 不同形状（数组 vs 字符串、去重 vs 不去重）。

// FieldFeatures 是 hello/welcome 上的可选键名。
const FieldFeatures = "features"

// WithFeatures 在 hello/welcome 载荷上置 `features`；空列表视为"不协商"，
// 直接把该键删掉（保证"置空"与"从未出现"是同一种字节）。
func WithFeatures(msg map[string]any, features []string) {
	if msg == nil {
		return
	}
	seen := make(map[string]bool, len(features))
	out := make([]any, 0, len(features))
	for _, f := range features {
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	if len(out) == 0 {
		delete(msg, FieldFeatures)
		return
	}
	msg[FieldFeatures] = out
}

// NegotiateFeatures 取 hello 声明与 welcome 回声的交集，保留声明顺序。
//
// 回声里出现但本端没声明的特性不算协商成功（防止对端单方面替本端开能力）；
// 本端声明但对端未回声的特性也不生效。未知特性在此被自然过滤。
func NegotiateFeatures(proposed, echoed []string) []string {
	if len(proposed) == 0 || len(echoed) == 0 {
		return nil
	}
	have := make(map[string]bool, len(echoed))
	for _, f := range echoed {
		if f != "" {
			have[f] = true
		}
	}
	out := make([]string, 0, len(proposed))
	seen := make(map[string]bool, len(proposed))
	for _, f := range proposed {
		if f == "" || seen[f] || !have[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FeaturesOf 读回可选特性列表；缺省或形状不对都返回空（不报错——未知即不启用）。
func FeaturesOf(msg map[string]any) []string {
	raw, ok := msg[FieldFeatures]
	if !ok {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}
