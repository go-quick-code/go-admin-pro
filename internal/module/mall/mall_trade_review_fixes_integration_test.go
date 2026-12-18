//go:build integration

// mall 交易域 PR #184 审查修复回归测试（真实 router + MySQL）：
//   - P1 金额试算越界保护（ADR 0007 Money.Mul/Add/Sub）：高价 SKU ×2 结算/下单 400
//     且无订单落库、库存不扣。
package mall_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-quick-code/go-admin-pro/internal/testutil"
)

// TestIntegrationTradeOrderAmountOutOfRange 高价 SKU ×2 越出 decimal(12,2)
// 上限：结算试算与下单均 400 中文「金额」越界文案，订单不落库、库存不扣。
func TestIntegrationTradeOrderAmountOutOfRange(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	spuID, skuID := tradeCreateSaleableSPU(t, env, adminToken, "高价越界商品", "9999999999.99", 5)
	memberID := tradeAdminCreateMember(t, env, adminToken, "13891009001")
	memberToken := tradeMemberToken(t, env, memberID)
	addressID := tradeInsertAddress(t, env, memberID, "高价用户")

	tradeAddCart(t, env, memberToken, skuID, 2)

	// 结算试算：单价 × 2 越界 → 400（文案说清金额越界）。
	status, api := env.Request(t, http.MethodGet, "/mall/app/trade/settlement", memberToken, nil)
	if status != http.StatusBadRequest || !strings.Contains(api.Msg, "金额") {
		t.Fatalf("越界金额试算应 400 且文案点名金额，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}

	// 下单：同样 400，不落订单、不扣库存。
	status, api = env.Request(t, http.MethodPost, "/mall/app/trade/order", memberToken,
		map[string]any{"addressId": addressID})
	if status != http.StatusBadRequest || !strings.Contains(api.Msg, "金额") {
		t.Fatalf("越界金额下单应 400 且文案点名金额，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}
	var orderCount int64
	if err := env.DB.Raw("SELECT COUNT(*) FROM trade_order").Row().Scan(&orderCount); err != nil {
		t.Fatalf("统计订单: %v", err)
	}
	if orderCount != 0 {
		t.Fatalf("越界下单不应落订单，实际 %d 笔", orderCount)
	}
	if got := tradeSKUStock(t, env, adminToken, spuID); got != 5 {
		t.Fatalf("越界下单不应扣库存，库存应仍为 5，实际 %d", got)
	}
}
