package hubsvc

// 用户自证 pin 表的文件装载（`hbs/8`，§6.3）。
//
// 为什么这件事不在 `cmd/hornetd` 里就地写：`AuthOptions.Users` 是**判定输入**，
// 它的形状与 fail-closed 语义属于认证面，拆到 `cmd` 会让"谁来保证空表＝全拒"变成
// 两个包各自理解一遍。binary 只负责"把路径给我、把告警打出去"。

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/identity"
)

// LoadUserPins 读 `{user_id: base64(Ed25519 公钥)}` 形式的 pin 表。
//
// 返回的告警是**逐条**的：非法条目丢弃但不静默——一张表里少一个用户的表现是
// "那个人的自证全被判 `UNKNOWN_USER`"，若不在启动时喊出来，运维只会去查签名代码。
//
// fail-closed 两档：
//   - 路径为空 / 读失败 / 整体解不开 → 空表（一个用户都不 pin）；
//   - 单条非法（base64 解不开、不是 32 字节、id 为空）→ 只丢这一条。
//
// 不做"路径给了就要求非空"的强校验：空表是合法状态（不使用用户面的部署），
// 而"路径给错了"已经由读失败的告警说清。
func LoadUserPins(path string) (identity.Pin, []string) {
	if path == "" {
		return identity.Pin{}, nil
	}
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		return identity.Pin{}, []string{
			fmt.Sprintf("读用户 pin 表 %s 失败：%v（按空表处理：任何用户自证都会被判 UNKNOWN_USER）", path, rerr),
		}
	}
	var table map[string]string
	if uerr := json.Unmarshal(raw, &table); uerr != nil {
		return identity.Pin{}, []string{
			fmt.Sprintf("用户 pin 表 %s 不是 {user_id: base64(pub)} 对象：%v（按空表处理）", path, uerr),
		}
	}
	return decodeUserPinsWarn(table)
}

// decodeUserPins 把字符串表解成 pin 表；坏条目逐条告警。
//
// 遍历顺序固定（按 user_id 排序）：告警顺序是给人读的，map 随机序会让同一份坏表
// 每次启动打印不同顺序，排错时无法比对两次运行。
func decodeUserPinsWarn(table map[string]string) (identity.Pin, []string) {
	pins := make(identity.Pin, len(table))
	var warns []string
	ids := make([]string, 0, len(table))
	for id := range table {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if id == "" {
			warns = append(warns, "用户 pin 表含空 user_id 条目：已丢弃（空 id 无法被任何 intent 命中）")
			continue
		}
		raw, derr := base64.StdEncoding.DecodeString(table[id])
		if derr != nil {
			warns = append(warns, fmt.Sprintf("用户 pin 表条目 %s 的公钥不是合法 base64：%v（已丢弃）", id, derr))
			continue
		}
		if len(raw) != 32 {
			warns = append(warns, fmt.Sprintf("用户 pin 表条目 %s 的公钥是 %d 字节，Ed25519 公钥必须是 32 字节（已丢弃）", id, len(raw)))
			continue
		}
		pins[id] = raw
	}
	return pins, warns
}
