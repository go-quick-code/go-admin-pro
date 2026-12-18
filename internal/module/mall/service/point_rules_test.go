package service_test

import (
	"strconv"
	"strings"
	"testing"

	mallservice "github.com/go-quick-code/go-admin-pro/internal/module/mall/service"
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
