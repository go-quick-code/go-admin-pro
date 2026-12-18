package service_test

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"

	mallservice "github.com/go-quick-code/go-admin-pro/internal/module/mall/service"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/money"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/xerr"
)

// point_rules_test.go 是积分字段级校验纯函数的表驱动测试（外部测试包；
// issue #175，docs/mall-mvp-spec.md §3.1/§3.4）：point_per_yuan ∈ [0, 1000]
// （0 = 支付不入账；上界防异常配置导致积分/余额 int 溢出与超发），非法一律
// 400 且文案点名值、字段与期望范围。

// TestValidatePointPerYuan 积分配置比例校验：负数与超上界 400；0 与边界值合法。
func TestValidatePointPerYuan(t *testing.T) {
	const wantMax = 1000 // 规格约定上界：每 1 元实付最高入账 1000 积分
	for _, valid := range []int{0, 1, 5, wantMax} {
		if err := mallservice.ValidatePointPerYuan(valid); err != nil {
			t.Fatalf("point_per_yuan=%d 应合法: %v", valid, err)
		}
	}

	for _, val := range []int{-1, wantMax + 1} {
		err := mallservice.ValidatePointPerYuan(val)
		if err == nil {
			t.Fatalf("point_per_yuan=%d 应拒绝", val)
		}
		e, ok := xerr.As(err)
		if !ok || e.Status != 400 {
			t.Fatalf("point_per_yuan=%d 应 400，实际 %v", val, err)
		}
		for _, want := range []string{"point_per_yuan", strconv.Itoa(val), strconv.Itoa(wantMax)} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("文案 %q 应含 %q", err.Error(), want)
			}
		}
	}
}

// TestOrderPayPoints 支付入账积分计算与溢出哨兵：实付整数元 × 每元积分
// （分位舍去）；结果超出 signed 32-bit 上限（2147483647）返回可被 errors.Is
// 识别的哨兵 ErrOrderPayPointsOverflow，并保留 400 业务错误语义。
func TestOrderPayPoints(t *testing.T) {
	okCases := []struct {
		name    string
		cents   int64
		perYuan int
		want    int
	}{
		{"默认比例整数元", 3990, 1, 39},
		{"每元 5 分", 3000, 5, 150},
		{"不足 1 元舍去", 99, 1, 0},
		{"比例为 0 不入账", 1000, 0, 0},
		{"比例为负不入账", 1000, -1, 0},
		{"上限边界恰好 2147483647", 2147483647 * 100, 1, math.MaxInt32},
	}
	for _, tc := range okCases {
		got, err := mallservice.OrderPayPoints(money.FromCents(tc.cents), tc.perYuan)
		if err != nil {
			t.Fatalf("%s: 不应报错: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s: got %d want %d", tc.name, got, tc.want)
		}
	}

	overflowCases := []struct {
		name    string
		cents   int64
		perYuan int
	}{
		{"超出上限 1 分", 2147483648 * 100, 1},
		{"比例乘出上限", 2147500 * 100, 1000},
		{"乘法防 int64 溢出分支", 10_000_000_000 * 100, 1_000_000_000},
	}
	for _, tc := range overflowCases {
		_, err := mallservice.OrderPayPoints(money.FromCents(tc.cents), tc.perYuan)
		if err == nil {
			t.Fatalf("%s: 应返回溢出错误", tc.name)
		}
		if !errors.Is(err, mallservice.ErrOrderPayPointsOverflow) {
			t.Fatalf("%s: 应为 ErrOrderPayPointsOverflow 哨兵，实际 %v", tc.name, err)
		}
		e, ok := xerr.As(err)
		if !ok || e.Status != 400 {
			t.Fatalf("%s: 应保留 400 业务错误语义，实际 %v", tc.name, err)
		}
	}
}
