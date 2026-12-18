package service

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-quick-code/go-admin-pro/internal/pkg/money"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/xerr"

	mallmodel "github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
)

// product_spu_rules.go 是商品 SPU/SKU 字段级与结构级校验的纯函数（issue
// #177，docs/mall-mvp-spec.md §3.2/§4；issue #195 补齐规格重复与详情字节
// 防线，docs/mall-review-followup-spec.md §5.4/§5.5；照
// product_rules.go/member_rules.go 形状）：
//   - SPU：名称必填 ≤128（rune 口径）、图文详情 UTF-8 字节数 ≤65535（TEXT
//     上限，空值允许）、上下架状态枚举 0 下架 / 1 上架、规格类型枚举 0 单
//     规格 / 1 多规格、市场价格非负（Money 口径）；
//   - SKU：售价必须 > 0（0 元订单无法支付）、划线价非负（Money）、库存
//     非负整数（[0, MaxInt32]，DB 列 int 上限）、结构（单规格恰一空
//     properties SKU / 多规格至少一 SKU 且每条至少一个规格项、同一 SKU 内
//     同一属性 ID 不得重复、同一 SPU 下两个 SKU 的规格项集合不得完全相同
//     （按属性 ID 与属性值 ID 比较、忽略项顺序）、主 SKU 至多一个——零个由
//     服务端默认首条，见 service/product_spu.go）、稳定 SKU ID（创建不得
//     携带非零 ID、更新同一请求非零 ID 不重复，#191）；
//   - 删除约束谓词：SPU「有订单引用禁删」（计数由 repo.CountOrdersBySPU
//     提供，T6 trade_order 落地前恒 0——照 T3 countSPUsByCategory 模式预留
//     接线点）、品牌「被 SPU 引用禁删」（T4 接线 T3 预留）。
//
// 规格引用的 propertyValueId 存在性与 value 归属属性（repo 查询，带 IO）不
// 在本文件——见 service/product_spu.go lookupPropertyValue。
//
// 非法值一律 400（删除约束 409），文案说清字段与期望格式（CODING_STANDARDS
// 「错误与文案」）。name 撞键 409 由 service 层翻译，不在本文件（纯函数无 IO）。

// PropertyValueRef 是 SKU 规格项的中性引用（rules 无 IO，调用方把 dto 拍平
// 传入；名称由 service 层按主数据反查写入快照，不进纯函数）。
type PropertyValueRef struct {
	PropertyID int64
	ValueID    int64
}

// SkuRuleInput 是 SKU 结构校验的中性输入（dto → rules 的拍平形状）。
type SkuRuleInput struct {
	Properties  []PropertyValueRef
	Price       money.Money
	MarketPrice money.Money
	Stock       int
	First       bool
}

// ValidateSPUName 校验 SPU 名称：必填、≤128 字（rune 口径，DB varchar(128)
// 按 rune 计——中文名不会被字节长度误伤）。
func ValidateSPUName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return xerr.BadRequest("商品名称不能为空")
	}
	if utf8.RuneCountInString(name) > 128 {
		return xerr.BadRequest("商品名称不能超过 128 字")
	}
	return nil
}

// SPUDetailMaxBytes 是 SPU 图文详情列（MySQL TEXT）的 UTF-8 字节上限。
const SPUDetailMaxBytes = 65535

// ValidateSPUDetail 校验 SPU 图文详情按 UTF-8 字节数不超过 65535（TEXT 上限）：
// 空值允许；超限 400（在落库前拦截，避免数据库报 1406 变 500）；创建与更新
// 共用同一口径。中文按 UTF-8 字节数而非 rune 数计。
func ValidateSPUDetail(detail string) error {
	if len(detail) > SPUDetailMaxBytes {
		return xerr.BadRequest(fmt.Sprintf(
			"图文详情过长：当前 %d 字节，UTF-8 编码后不能超过 %d 字节（期望不超过 %d 字节）",
			len(detail), SPUDetailMaxBytes, SPUDetailMaxBytes))
	}
	return nil
}

// ValidateSPUStatus 校验上下架状态枚举：0 下架 / 1 上架（数值对齐芋道
// ProductSpuStatusEnum；只有上架可被购买——购买边界随 T5）。
func ValidateSPUStatus(status int8) error {
	if status != mallmodel.ProductSPUStatusOff && status != mallmodel.ProductSPUStatusOn {
		return xerr.BadRequest(fmt.Sprintf("商品状态 %d 不合法：期望 0 下架 / 1 上架", status))
	}
	return nil
}

// ValidateSPUSpecType 校验规格类型枚举：0 单规格 / 1 多规格。
func ValidateSPUSpecType(specType int8) error {
	if specType != mallmodel.ProductSpecTypeSingle && specType != mallmodel.ProductSpecTypeMulti {
		return xerr.BadRequest(fmt.Sprintf("规格类型 %d 不合法：期望 0 单规格 / 1 多规格", specType))
	}
	return nil
}

// ValidateNonNegativeMoney 校验金额非负（Money 口径：decimal(12,2) 分值存储，
// 类型已保证精度与两位小数，这里只锁符号语义——负数 400）。label 进文案，
// 如「市场价格」「SKU 划线价」。
func ValidateNonNegativeMoney(label string, m money.Money) error {
	if m.Cents() < 0 {
		return xerr.BadRequest(fmt.Sprintf("%s %s 不合法：不能为负数（期望 ≥0 的金额）", label, m))
	}
	return nil
}

// ValidatePositiveMoney 校验金额必须大于 0（SKU 售价：0 元 SKU 会产出无法
// 支付的订单——pay CreateOrder 拒绝 Price <= 0）。label 进文案。
func ValidatePositiveMoney(label string, m money.Money) error {
	if m.Cents() <= 0 {
		return xerr.BadRequest(fmt.Sprintf("%s %s 不合法：必须大于 0（期望 > 0 的金额）", label, m))
	}
	return nil
}

// ValidateSKUStock 校验库存非负整数：[0, math.MaxInt32]（DB 列 int 上限；
// T6 下单按行锁条件扣减，负库存无意义）。
func ValidateSKUStock(stock int) error {
	if stock < 0 {
		return xerr.BadRequest(fmt.Sprintf("SKU 库存 %d 不合法：不能为负数（期望 ≥0 的整数）", stock))
	}
	if stock > math.MaxInt32 {
		return xerr.BadRequest(fmt.Sprintf("SKU 库存 %d 不合法：超过上限 %d（期望 [0, %d] 的整数）",
			stock, int64(math.MaxInt32), int64(math.MaxInt32)))
	}
	return nil
}

// ValidateSPUSKUs 校验 SPU 的 SKU 集合结构（spec §3.2「spec_type（单规格/
// 多规格）」+ SKU properties 形状）：
//   - 单规格：恰一条 SKU 且 properties 为空（价格/库存挂唯一 SKU）；
//   - 多规格：至少一条 SKU，每条至少一个规格项，同一 SKU 内同一属性 ID 不得
//     出现多次（即使属性值不同，重复即同一属性多值冲突变体），同一 SPU 下
//     两个 SKU 的规格项集合不得完全相同（按属性 ID 与属性值 ID 比较、忽略
//     规格项顺序；重复即同规格变体重复报价）；错误文案指明冲突 SKU 序号；
//   - 主 SKU（first）至多一个——零个合法，服务端默认首条为主 SKU（前端
//     不选也能落库，展示口径稳定）。
//
// 纯函数：调用方传入拍平后的 SKU 输入；规格项引用的属性值存在性/归属由
// service 层查库校验（404/400），不在此。
func ValidateSPUSKUs(specType int8, skus []SkuRuleInput) error {
	if err := ValidateSPUSpecType(specType); err != nil {
		return err
	}
	switch specType {
	case mallmodel.ProductSpecTypeSingle:
		if len(skus) != 1 {
			return xerr.BadRequest(fmt.Sprintf("单规格商品必须且只能有一条 SKU，实际 %d 条", len(skus)))
		}
		if len(skus[0].Properties) != 0 {
			return xerr.BadRequest("单规格 SKU 不能携带规格项（properties 须为空）")
		}
	case mallmodel.ProductSpecTypeMulti:
		if len(skus) == 0 {
			return xerr.BadRequest("多规格商品至少一条 SKU")
		}
		for i, sku := range skus {
			if len(sku.Properties) == 0 {
				return xerr.BadRequest(fmt.Sprintf("第 %d 条 SKU 未设置规格项：多规格商品每条 SKU 至少一个规格项", i+1))
			}
			seenProps := make(map[int64]struct{}, len(sku.Properties))
			for _, ref := range sku.Properties {
				if _, dup := seenProps[ref.PropertyID]; dup {
					return xerr.BadRequest(fmt.Sprintf(
						"第 %d 条 SKU 规格项重复：属性 propertyId=%d 出现多次（同一 SKU 每个属性只能出现一次）",
						i+1, ref.PropertyID))
				}
				seenProps[ref.PropertyID] = struct{}{}
			}
		}
		seenCombos := make(map[string]int, len(skus))
		for i, sku := range skus {
			key := skuPropertySetKey(sku.Properties)
			if first, dup := seenCombos[key]; dup {
				return xerr.BadRequest(fmt.Sprintf(
					"第 %d 条与第 %d 条 SKU 规格组合重复：规格项集合完全相同（按属性 ID 与属性值 ID 比较，忽略顺序）",
					first+1, i+1))
			}
			seenCombos[key] = i
		}
	}
	firstCount := 0
	for _, sku := range skus {
		if sku.First {
			firstCount++
		}
	}
	if firstCount > 1 {
		return xerr.BadRequest(fmt.Sprintf("主 SKU（first）只能有一个，实际 %d 个", firstCount))
	}
	return nil
}

// skuPropertySetKey 把 SKU 规格项集合规约为与项顺序无关的比较键（按属性 ID、
// 属性值 ID 排序后拼接）；同 SKU 内属性 ID 已去重，键相同即属性值组合完全
// 相同。调用方传入的切片不被修改。
func skuPropertySetKey(refs []PropertyValueRef) string {
	pairs := make([]PropertyValueRef, len(refs))
	copy(pairs, refs)
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].PropertyID != pairs[j].PropertyID {
			return pairs[i].PropertyID < pairs[j].PropertyID
		}
		return pairs[i].ValueID < pairs[j].ValueID
	})
	var b strings.Builder
	for _, p := range pairs {
		b.WriteString(strconv.FormatInt(p.PropertyID, 10))
		b.WriteByte('=')
		b.WriteString(strconv.FormatInt(p.ValueID, 10))
		b.WriteByte(';')
	}
	return b.String()
}

// ValidateSPUSKUCreateIDs 校验创建 SPU 的 SKU 保存项均不携带 SKU ID：创建时
// SKU 尚未存在，非零 ID 一律 400（issue #191，规格 §3）。
func ValidateSPUSKUCreateIDs(ids []int64) error {
	for i, id := range ids {
		if id != 0 {
			return xerr.BadRequest(fmt.Sprintf("创建商品时 SKU 不能携带 ID（第 %d 条 SKU 的 id=%d）", i+1, id))
		}
	}
	return nil
}

// ValidateSPUSKUUpdateIDs 校验更新 SPU 的 SKU ID 不重复（忽略 0——0 表示新建；
// 全部为 0 走旧式全量替换，恒合法）。重复 ID 一律 400（issue #191，规格 §3）。
func ValidateSPUSKUUpdateIDs(ids []int64) error {
	seen := make(map[int64]int, len(ids))
	for i, id := range ids {
		if id == 0 {
			continue
		}
		if first, dup := seen[id]; dup {
			return xerr.BadRequest(fmt.Sprintf("SKU ID 重复：第 %d 条与第 %d 条 SKU 均为 id=%d", first+1, i+1, id))
		}
		seen[id] = i
	}
	return nil
}

// SPUDeleteGuard 是 SPU 删除约束的输入快照（引用计数由调用方查询，纯函数
// 只做判定）。
type SPUDeleteGuard struct {
	// OrderCount 是引用该 SPU 的订单数（repo.CountOrdersBySPU，T6 trade_order
	// 落地前恒 0——照 T3 countSPUsByCategory 模式预留接线点）。
	OrderCount int64
}

// ValidateSPUDelete 校验 SPU 删除约束（spec §4「删除约束：有订单引用不可删」）：
// 返回 nil 表示可删，否则 409。被订单引用的 SPU 禁删（订单项成交快照之外，
// 售后/对账要按 spu_id 回查主数据）。SKU 不拦删除：删除事务级联软删全部
// SKU（SKU 只经 SPU 创建/更新保存产生，无独立删除端点；不变量要求每 SPU
// 至少一条 SKU，拦「有 SKU」会让 SPU 永不可删——级联口径见 repo.DeleteSKUsBySPU）。
func ValidateSPUDelete(guard SPUDeleteGuard) error {
	if guard.OrderCount > 0 {
		return xerr.Conflict("商品已被订单引用，无法删除，请先处理相关订单")
	}
	return nil
}

// BrandDeleteGuard 是品牌删除约束的输入快照（引用计数由调用方查询）。
type BrandDeleteGuard struct {
	// SPUCount 是引用该品牌的 SPU 数（repo.CountSPUsByBrand，软删 SPU 不算）。
	SPUCount int64
}

// ValidateBrandDelete 校验品牌删除约束（T4 接线 T3 预留谓词，spec §3.2
// product_spu.brand_id 引用）：被 SPU 引用禁删（409）——品牌是 SPU 的展示
// 归属，先调整商品品牌再删。
func ValidateBrandDelete(guard BrandDeleteGuard) error {
	if guard.SPUCount > 0 {
		return xerr.Conflict("品牌下存在商品（SPU）引用，无法删除，请先调整商品品牌")
	}
	return nil
}
