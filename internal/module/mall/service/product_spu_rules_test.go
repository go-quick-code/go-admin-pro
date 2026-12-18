package service_test

import (
	"strings"
	"testing"

	"github.com/go-quick-code/go-admin-pro/internal/pkg/money"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/xerr"

	mallmodel "github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	mallservice "github.com/go-quick-code/go-admin-pro/internal/module/mall/service"
)

// product_spu_rules_test.go 是 SPU/SKU 校验规则的纯函数表驱动测试（外部测试
// 包，照 member_rules_test 形状；issue #177，docs/mall-mvp-spec.md §3.2/§4）。
// 唯一冲突（name 撞键 409）、规格引用的属性值存在性（repo 查询）、删除守卫
// 的引用计数查询与租户隔离由 HTTP 集成测试覆盖；这里锁字段级与结构级校验
// 语义：非法值一律 400/409，文案说清字段与期望格式。
//
// 锁定的规则清单（票面验收）：
//   - SKU 售价必须 > 0、划线价与市场价格非负（Money 口径：decimal(12,2)，分值存储）；
//   - 库存非负整数（负数 400，超 int 上限 400）；
//   - 多规格至少一 SKU；单规格恰一空 properties SKU；
//   - SKU 结构：规格项去重、主 SKU（first）至多一个（零个由服务端默认首条）；
//   - SPU 删除约束：有订单引用 409（计数由 repo 提供，T6 前恒 0）；
//   - 品牌删除约束：被 SPU 引用 409（T4 接线 T3 预留谓词）。

// TestValidateSPUName SPU 名称校验表：必填、≤128 字（rune 口径）。
func TestValidateSPUName(t *testing.T) {
	long := strings.Repeat("商", 128)
	if err := mallservice.ValidateSPUName(long); err != nil {
		t.Fatalf("128 字名称不应报错: %v", err)
	}
	cases := []struct {
		name    string
		input   string
		wantMsg string
	}{
		{"空名称", "   ", "不能为空"},
		{"超长", strings.Repeat("商", 129), "128 字"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := mallservice.ValidateSPUName(tc.input)
			if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("报错 %v 应含 %q", err, tc.wantMsg)
			}
			e, ok := xerr.As(err)
			if !ok || e.Status != 400 {
				t.Fatalf("字段校验失败应为 400 业务错误，实际 %v", err)
			}
		})
	}
}

// TestValidateSPUDetail 图文详情按 UTF-8 字节数不超过 65535 校验：空值允许，
// 恰好 65535 字节（含多字节中文）允许，超过 1 字节即 400 并说明字节数与上限。
func TestValidateSPUDetail(t *testing.T) {
	for _, tc := range []struct {
		name   string
		detail string
	}{
		{"空值", ""},
		{"ASCII 恰好 65535 字节", strings.Repeat("a", 65535)},
		{"中文恰好 65535 字节", strings.Repeat("商", 21845)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := mallservice.ValidateSPUDetail(tc.detail); err != nil {
				t.Fatalf("%s 不应报错: %v", tc.name, err)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		detail string
	}{
		{"ASCII 超 1 字节", strings.Repeat("a", 65536)},
		{"中文超 1 字节（按字节非 rune）", strings.Repeat("商", 21845) + "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := mallservice.ValidateSPUDetail(tc.detail)
			if err == nil || !strings.Contains(err.Error(), "65535") ||
				!strings.Contains(err.Error(), "字节") || !strings.Contains(err.Error(), "图文详情") {
				t.Fatalf("%s 应 400 并说明字节上限，实际 %v", tc.name, err)
			}
			if e, ok := xerr.As(err); !ok || e.Status != 400 {
				t.Fatalf("%s 应为 400 业务错误，实际 %v", tc.name, err)
			}
		})
	}
}

// TestValidateSPUStatusAndSpecType 上下架状态与规格类型枚举表。
func TestValidateSPUStatusAndSpecType(t *testing.T) {
	for _, status := range []int8{mallmodel.ProductSPUStatusOff, mallmodel.ProductSPUStatusOn} {
		if err := mallservice.ValidateSPUStatus(status); err != nil {
			t.Fatalf("合法状态 %d 不应报错: %v", status, err)
		}
	}
	for _, specType := range []int8{mallmodel.ProductSpecTypeSingle, mallmodel.ProductSpecTypeMulti} {
		if err := mallservice.ValidateSPUSpecType(specType); err != nil {
			t.Fatalf("合法规格类型 %d 不应报错: %v", specType, err)
		}
	}
	for _, tc := range []struct {
		name  string
		input int8
		want  string
	}{
		{"状态越界", 2, "商品状态"},
		{"规格类型越界", 3, "规格类型"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.name == "状态越界" {
				err = mallservice.ValidateSPUStatus(tc.input)
			} else {
				err = mallservice.ValidateSPUSpecType(tc.input)
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("报错 %v 应含 %q", err, tc.want)
			}
			e, ok := xerr.As(err)
			if !ok || e.Status != 400 {
				t.Fatalf("应为 400 业务错误，实际 %v", err)
			}
		})
	}
}

// TestValidateNonNegativeMoney 金额 Money 口径：非负（负数 400）；Money 值
// 已由类型保证 decimal(12,2) 精度（分值存储，不经过 float64），纯函数只锁
// 符号语义。
func TestValidateNonNegativeMoney(t *testing.T) {
	for _, text := range []string{"0", "0.00", "12.34", "9999999999.99"} {
		m, err := money.ParseMoney(text)
		if err != nil {
			t.Fatalf("ParseMoney(%q): %v", text, err)
		}
		if err := mallservice.ValidateNonNegativeMoney("售价", m); err != nil {
			t.Fatalf("非负金额 %q 不应报错: %v", text, err)
		}
	}
	neg, err := money.ParseMoney("-0.01")
	if err != nil {
		t.Fatalf("ParseMoney(-0.01): %v", err)
	}
	err = mallservice.ValidateNonNegativeMoney("售价", neg)
	want := "售价 -0.01 不合法：不能为负数（期望 ≥0 的金额）"
	if err == nil || err.Error() != want {
		t.Fatalf("负数金额应报 %q，实际 %v", want, err)
	}
	if e, ok := xerr.As(err); !ok || e.Status != 400 {
		t.Fatalf("应为 400 业务错误，实际 %v", err)
	}
}

// TestValidatePositiveMoney SKU 售价必须大于 0（0 元会产生无法支付的订单）；
// 正数放行，0 与负数 400 并带值与期望。
func TestValidatePositiveMoney(t *testing.T) {
	for _, text := range []string{"0.01", "1.00", "12.34", "9999999999.99"} {
		m, err := money.ParseMoney(text)
		if err != nil {
			t.Fatalf("ParseMoney(%q): %v", text, err)
		}
		if err := mallservice.ValidatePositiveMoney("SKU 售价", m); err != nil {
			t.Fatalf("正售价 %q 不应报错: %v", text, err)
		}
	}
	for _, tc := range []struct {
		text string
		want string
	}{
		{"0", "SKU 售价 0.00 不合法：必须大于 0（期望 > 0 的金额）"},
		{"0.00", "SKU 售价 0.00 不合法：必须大于 0（期望 > 0 的金额）"},
		{"-0.01", "SKU 售价 -0.01 不合法：必须大于 0（期望 > 0 的金额）"},
	} {
		m, err := money.ParseMoney(tc.text)
		if err != nil {
			t.Fatalf("ParseMoney(%q): %v", tc.text, err)
		}
		err = mallservice.ValidatePositiveMoney("SKU 售价", m)
		if err == nil || err.Error() != tc.want {
			t.Fatalf("售价 %s 应报 %q，实际 %v", tc.text, tc.want, err)
		}
		if e, ok := xerr.As(err); !ok || e.Status != 400 {
			t.Fatalf("售价 %s 应为 400 业务错误，实际 %v", tc.text, err)
		}
	}
}

// TestValidateSKUStock 库存非负整数表。
func TestValidateSKUStock(t *testing.T) {
	for _, stock := range []int{0, 1, 2147483647} {
		if err := mallservice.ValidateSKUStock(stock); err != nil {
			t.Fatalf("合法库存 %d 不应报错: %v", stock, err)
		}
	}
	for _, tc := range []struct {
		name  string
		stock int
		want  string
	}{
		{"负库存", -1, "SKU 库存 -1 不合法：不能为负数（期望 ≥0 的整数）"},
		{"超 int32 上限", 2147483648, "SKU 库存 2147483648 不合法：超过上限 2147483647（期望 [0, 2147483647] 的整数）"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := mallservice.ValidateSKUStock(tc.stock)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("报错 %v 应等于 %q", err, tc.want)
			}
			if e, ok := xerr.As(err); !ok || e.Status != 400 {
				t.Fatalf("应为 400 业务错误，实际 %v", err)
			}
		})
	}
}

// TestValidateSPUSKUs SKU 结构校验表：单规格恰一空 properties SKU、多规格
// 至少一 SKU 且每条至少一个规格项、规格项去重、主 SKU（first）至多一个。
func TestValidateSPUSKUs(t *testing.T) {
	red := mallservice.PropertyValueRef{PropertyID: 1, ValueID: 11}
	blue := mallservice.PropertyValueRef{PropertyID: 1, ValueID: 12}
	std16g := mallservice.SkuRuleInput{Properties: []mallservice.PropertyValueRef{red}, First: true}
	std32g := mallservice.SkuRuleInput{Properties: []mallservice.PropertyValueRef{blue}}

	// 合法形态：单规格恰一空 SKU；多规格 ≥1 条非空 SKU。
	if err := mallservice.ValidateSPUSKUs(mallmodel.ProductSpecTypeSingle,
		[]mallservice.SkuRuleInput{{}}); err != nil {
		t.Fatalf("单规格空 SKU 不应报错: %v", err)
	}
	if err := mallservice.ValidateSPUSKUs(mallmodel.ProductSpecTypeMulti,
		[]mallservice.SkuRuleInput{std16g, std32g}); err != nil {
		t.Fatalf("多规格双 SKU 不应报错: %v", err)
	}

	cases := []struct {
		name     string
		specType int8
		skus     []mallservice.SkuRuleInput
		wantMsg  string
	}{
		{"单规格缺 SKU", mallmodel.ProductSpecTypeSingle, nil, "单规格"},
		{"单规格多条 SKU", mallmodel.ProductSpecTypeSingle,
			[]mallservice.SkuRuleInput{{}, {}}, "单规格"},
		{"单规格带规格项", mallmodel.ProductSpecTypeSingle,
			[]mallservice.SkuRuleInput{{Properties: []mallservice.PropertyValueRef{red}}}, "单规格"},
		{"多规格缺 SKU", mallmodel.ProductSpecTypeMulti, nil, "至少一条"},
		{"多规格空规格项", mallmodel.ProductSpecTypeMulti,
			[]mallservice.SkuRuleInput{{}}, "规格项"},
		{"多规格单条也合法——不报错才对", mallmodel.ProductSpecTypeMulti,
			[]mallservice.SkuRuleInput{std16g}, ""},
		{"规格项重复", mallmodel.ProductSpecTypeMulti,
			[]mallservice.SkuRuleInput{{Properties: []mallservice.PropertyValueRef{red, red}}}, "重复"},
		{"同 SKU 同属性不同值", mallmodel.ProductSpecTypeMulti,
			[]mallservice.SkuRuleInput{{Properties: []mallservice.PropertyValueRef{red, blue}}}, "属性"},
		{"主 SKU 多个", mallmodel.ProductSpecTypeMulti,
			[]mallservice.SkuRuleInput{{Properties: []mallservice.PropertyValueRef{red}, First: true},
				{Properties: []mallservice.PropertyValueRef{blue}, First: true}}, "主 SKU"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := mallservice.ValidateSPUSKUs(tc.specType, tc.skus)
			if tc.name == "多规格单条也合法——不报错才对" {
				if err != nil {
					t.Fatalf("多规格单条 SKU 不应报错: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("报错 %v 应含 %q", err, tc.wantMsg)
			}
			if e, ok := xerr.As(err); !ok || e.Status != 400 {
				t.Fatalf("应为 400 业务错误，实际 %v", err)
			}
		})
	}
}

// TestValidateSPUSKUsDuplicateCombination 同一 SPU 下两个 SKU 的规格项集合
// 完全相同（按属性 ID 与属性值 ID 比较、忽略项顺序）→ 400 并指明冲突的两条
// SKU；组合不同（值或属性项不同）正常放行。单规格不适用。
func TestValidateSPUSKUsDuplicateCombination(t *testing.T) {
	red := mallservice.PropertyValueRef{PropertyID: 1, ValueID: 11}
	blue := mallservice.PropertyValueRef{PropertyID: 1, ValueID: 12}
	std := mallservice.PropertyValueRef{PropertyID: 2, ValueID: 21}

	// 组合不同：不同值、或规格项集合不同，均合法。
	for _, tc := range []struct {
		name string
		skus []mallservice.SkuRuleInput
	}{
		{"单属性不同值", []mallservice.SkuRuleInput{
			{Properties: []mallservice.PropertyValueRef{red}},
			{Properties: []mallservice.PropertyValueRef{blue}},
		}},
		{"多属性不同值", []mallservice.SkuRuleInput{
			{Properties: []mallservice.PropertyValueRef{red, std}},
			{Properties: []mallservice.PropertyValueRef{blue, std}},
		}},
		{"规格项集合不同", []mallservice.SkuRuleInput{
			{Properties: []mallservice.PropertyValueRef{red, std}},
			{Properties: []mallservice.PropertyValueRef{red}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := mallservice.ValidateSPUSKUs(mallmodel.ProductSpecTypeMulti, tc.skus); err != nil {
				t.Fatalf("组合不同不应报错: %v", err)
			}
		})
	}

	// 组合相同：同序与乱序（忽略规格项顺序）均 400，文案指明两条冲突 SKU。
	for _, tc := range []struct {
		name string
		skus []mallservice.SkuRuleInput
	}{
		{"组合相同同序", []mallservice.SkuRuleInput{
			{Properties: []mallservice.PropertyValueRef{red, std}},
			{Properties: []mallservice.PropertyValueRef{red, std}},
		}},
		{"组合相同乱序", []mallservice.SkuRuleInput{
			{Properties: []mallservice.PropertyValueRef{red, std}},
			{Properties: []mallservice.PropertyValueRef{std, red}},
		}},
		{"第三条与第一条冲突", []mallservice.SkuRuleInput{
			{Properties: []mallservice.PropertyValueRef{red}},
			{Properties: []mallservice.PropertyValueRef{blue}},
			{Properties: []mallservice.PropertyValueRef{red}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := mallservice.ValidateSPUSKUs(mallmodel.ProductSpecTypeMulti, tc.skus)
			if err == nil || !strings.Contains(err.Error(), "SKU 规格组合重复") ||
				!strings.Contains(err.Error(), "第 1 条") {
				t.Fatalf("重复组合应 400 并指明冲突 SKU 序号，实际 %v", err)
			}
			if e, ok := xerr.As(err); !ok || e.Status != 400 {
				t.Fatalf("应为 400 业务错误，实际 %v", err)
			}
		})
	}
}

// TestValidateSPUSKUCreateIDs 创建 SPU 的 SKU ID 校验：全部为 0 合法；
// 任意非零 ID 400 并指明第几条。
func TestValidateSPUSKUCreateIDs(t *testing.T) {
	if err := mallservice.ValidateSPUSKUCreateIDs(nil); err != nil {
		t.Fatalf("空列表不应报错: %v", err)
	}
	if err := mallservice.ValidateSPUSKUCreateIDs([]int64{0, 0}); err != nil {
		t.Fatalf("全 0 不应报错: %v", err)
	}
	err := mallservice.ValidateSPUSKUCreateIDs([]int64{0, 7})
	if err == nil || !strings.Contains(err.Error(), "第 2 条") || !strings.Contains(err.Error(), "7") {
		t.Fatalf("非零 ID 应报 400 并指明位置与值，实际 %v", err)
	}
	if e, ok := xerr.As(err); !ok || e.Status != 400 {
		t.Fatalf("应为 400 业务错误，实际 %v", err)
	}
}

// TestValidateSPUSKUUpdateIDs 更新 SPU 的 SKU ID 去重校验：0 表新建可重复；
// 非零 ID 重复 400 并指明重复的两条；全 0（旧式全量替换）合法。
func TestValidateSPUSKUUpdateIDs(t *testing.T) {
	for _, ids := range [][]int64{
		nil,
		{0},
		{0, 0, 0},
		{3, 0, 5, 0},
	} {
		if err := mallservice.ValidateSPUSKUUpdateIDs(ids); err != nil {
			t.Fatalf("合法 ID 列表 %v 不应报错: %v", ids, err)
		}
	}
	err := mallservice.ValidateSPUSKUUpdateIDs([]int64{3, 0, 3})
	if err == nil || !strings.Contains(err.Error(), "重复") ||
		!strings.Contains(err.Error(), "第 1 条") || !strings.Contains(err.Error(), "第 3 条") {
		t.Fatalf("重复非零 ID 应报 400 并指明两条位置，实际 %v", err)
	}
	if e, ok := xerr.As(err); !ok || e.Status != 400 {
		t.Fatalf("应为 400 业务错误，实际 %v", err)
	}
}

// TestValidateSPUDelete SPU 删除约束：有订单引用 409（引用计数由 repo 查询
// 提供——T6 trade_order 落地前恒 0，谓词调用点照 T3 countSPUsByCategory
// 模式预留）；无引用放行。
func TestValidateSPUDelete(t *testing.T) {
	if err := mallservice.ValidateSPUDelete(mallservice.SPUDeleteGuard{}); err != nil {
		t.Fatalf("无订单引用不应报错: %v", err)
	}
	err := mallservice.ValidateSPUDelete(mallservice.SPUDeleteGuard{OrderCount: 1})
	if err == nil || !strings.Contains(err.Error(), "订单") {
		t.Fatalf("有订单引用应报 409 含「订单」，实际 %v", err)
	}
	if e, ok := xerr.As(err); !ok || e.Status != 409 {
		t.Fatalf("删除约束应为 409 业务错误，实际 %v", err)
	}
}

// TestValidateBrandDelete 品牌删除约束（T4 接线 T3 预留谓词）：被 SPU 引用
// 409，无引用放行。
func TestValidateBrandDelete(t *testing.T) {
	if err := mallservice.ValidateBrandDelete(mallservice.BrandDeleteGuard{}); err != nil {
		t.Fatalf("无 SPU 引用不应报错: %v", err)
	}
	err := mallservice.ValidateBrandDelete(mallservice.BrandDeleteGuard{SPUCount: 2})
	if err == nil || !strings.Contains(err.Error(), "商品") {
		t.Fatalf("被 SPU 引用应报 409 含「商品」，实际 %v", err)
	}
	if e, ok := xerr.As(err); !ok || e.Status != 409 {
		t.Fatalf("删除约束应为 409 业务错误，实际 %v", err)
	}
}
