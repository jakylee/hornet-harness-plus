package blockmanifest

// 声明摘要（declaration digest）的**唯一实现**。
//
// 口径：`SHA256(JCS(声明去掉 digest 与 integrity.sha256))`。构建期回填
// （`tools/buildclosure -emit-digests`）与运行期装载校验必须用同一实现，
// 否则"构建期写入的 digest"与"运行期重算的 digest"会成为两套口径，
// 表现为"清单没变但装载失败"或相反。故本函数只在此处定义，
// `closurebuild` 与 `lazyloader` 的校验入口都调用它，不各自复写。

import (
	"encoding/hex"
	"encoding/json"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// DeclarationDigest 计算一份积木声明的摘要。
//
// 入参是声明的原始 JSON 形态（`map[string]any`）：既要覆盖 L3 的附加字段，
// 又不能因结构体字段增删而改变口径。`digest` 与 `integrity.sha256` 不参与
// 计算——前者是本函数的输出，后者是同一值的副本，参与计算会自指。
func DeclarationDigest(block map[string]any) (string, error) {
	body := map[string]any{}
	for k, v := range block {
		if k == "digest" {
			continue
		}
		if k == "integrity" {
			if m, ok := v.(map[string]any); ok {
				cp := map[string]any{}
				for ik, iv := range m {
					if ik != "sha256" {
						cp[ik] = iv
					}
				}
				body[k] = cp
				continue
			}
		}
		body[k] = v
	}
	sum, err := jcs.Hash(body)
	if err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// DeclarationDigestOf 接受结构体声明，按其 JSON 形态计算摘要。
// 供只有结构体、没有原始字节的调用方使用（口径与 DeclarationDigest 相同）。
func DeclarationDigestOf(b Block) (string, error) {
	raw, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", err
	}
	return DeclarationDigest(m)
}

// DeclarationDigestBytes 从声明的原始 JSON 字节计算摘要。
//
// 运行期装载拿到的是盘上的字节，先解析成 map 再交给唯一实现——不引入第二套
// 序列化口径（`jcs` 仍只被调用一次）。
func DeclarationDigestBytes(raw []byte) (string, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", err
	}
	return DeclarationDigest(m)
}
