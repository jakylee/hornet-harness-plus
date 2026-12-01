package wire

// 可选特性的登记表（`13.txt` P19-3 第 2 条；`D-233`）。
//
// 目的只有一个：**新增特性必须留下三样东西**——命名空间、字节面影响、失效条件。
// 没有这三样，"可选特性"就会退化成"谁都能加、谁都不知道它对旧端意味着什么"。
//
// 三条纪律：
//  1. **名字必须带命名空间**（`<域>.<名>`）。无命名空间的特性在跨实现对照时无法归组，
//     也无法判断"这个特性属于哪个契约面"。
//  2. **字节面影响只写指针 + 一句结论**，不复制《权威方案》§14.4.1 的正文——那边是定义处。
//  3. **失效条件必填**：写清"什么情况下这条特性必须下线/改名"，否则它就是永久的兼容包袱。
type FeatureReg struct {
	// Name 与 `wire.Feature*` 常量的字面量逐字相等。
	Name string
	// Namespace 是名字里第一个点之前的部分，必须与 Name 自洽。
	Namespace string
	// Impact 是"加了它，字节面变不变"的一句结论，附定义处指针（`§x` 或 `decisions.md#D-xxx`）。
	Impact string
	// Retire 是失效条件：出现即须下线、改名或升代次处理。
	Retire string
	// Source 指向该特性的引入决策。
	Source string
}

// RegisteredFeatures 是特性的唯一登记表，顺序固定（按引入先后）。
//
// 加新特性时必须同批：① 在 `wire` 加 `Feature*` 常量；② 在本表加一行；
// ③ 在《权威方案》§14.4.1 登记。三处缺一，`tools/checkfeatures` 即失败。
func RegisteredFeatures() []FeatureReg {
	return []FeatureReg{
		{
			Name:      FeatureCreditFinalOnly,
			Namespace: "credit",
			Impact:    "不改帧格式与签名材料；协商成功后 `credit` 由多帧改单帧全文投递，未协商时字节同 b1（《权威方案》§14.4.1；`D-227`）",
			Retire:    "任一实现无法在多帧路径上保持向后兼容，或该特性被纳入签名材料时（后者须升 `hbs/9`）",
			Source:    "decisions.md#D-227",
		},
	}
}
