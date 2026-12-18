//go:build integration

// mall 交易域 PR #184 审查修复回归测试（真实 router + MySQL）：
//   - P1 金额试算越界保护（ADR 0007 Money.Mul/Add/Sub）：高价 SKU ×2 结算/下单 400
//     且无订单落库、库存不扣。
package mall_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	mallmodel "github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	paymodel "github.com/go-quick-code/go-admin-pro/internal/module/pay/model"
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

// TestIntegrationTradePayReusedClosedOrExpiredPayOrder 复用已关闭/过期 pay
// 单：/pay 不再 Submit（避免 pay 侧永久 409），同事务关闭 mall 订单（40，
// close_reason 注明失效原因）+ 回补库存，返回 409 提示重新下单。
func TestIntegrationTradePayReusedClosedOrExpiredPayOrder(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	memberID, memberToken := payTestEnvMember(t, env, adminToken, "13891009002")
	spuID, skuID := tradeCreateSaleableSPU(t, env, adminToken, "失效支付单商品", "10.00", 5)
	addressID := tradeInsertAddress(t, env, memberID, "失效支付单用户")

	// 场景一：pay 单已关闭（30）。
	tradeAddCart(t, env, memberToken, skuID, 2)
	orderClosed := tradeCreateOrder(t, env, memberToken, addressID, "pay 单已关闭")
	idClosed := int64(orderClosed["id"].(float64))
	payClosed := payFindPayOrder(t, env, orderClosed["no"].(string))
	if err := env.DB.Exec("UPDATE pay_order SET status = ? WHERE id = ?",
		paymodel.OrderStatusClosed, payClosed.ID).Error; err != nil {
		t.Fatalf("直改 pay 单状态: %v", err)
	}
	status, api := env.Request(t, http.MethodPost,
		"/mall/app/trade/order/"+itoa(idClosed)+"/pay", memberToken,
		map[string]any{"channelCode": "mock"})
	if status != http.StatusConflict || !strings.Contains(api.Msg, "重新下单") {
		t.Fatalf("已关闭 pay 单发起支付应 409 提示重新下单，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}
	mallRow := payReadMallOrder(t, env, idClosed)
	if mallRow.Status != mallmodel.TradeOrderStatusClosed || mallRow.CloseTime == nil ||
		!strings.Contains(mallRow.CloseReason, "支付单已关闭") {
		t.Fatalf("已关闭 pay 单应关闭 mall 订单 40 并落 close_time/reason：%+v", mallRow)
	}
	if payCountExtensions(t, env, payClosed.ID) != 0 {
		t.Fatalf("失效 pay 单不应再发起支付（extension 应为 0）")
	}
	if got := tradeSKUStock(t, env, adminToken, spuID); got != 5 {
		t.Fatalf("关单应回补库存至 5，实际 %d", got)
	}

	// 场景二：pay 单待支付但已过期（expire_time 已过）。
	tradeAddCart(t, env, memberToken, skuID, 1)
	orderExpired := tradeCreateOrder(t, env, memberToken, addressID, "pay 单已过期")
	idExpired := int64(orderExpired["id"].(float64))
	payExpired := payFindPayOrder(t, env, orderExpired["no"].(string))
	if err := env.DB.Exec("UPDATE pay_order SET expire_time = ? WHERE id = ?",
		time.Now().Add(-time.Hour), payExpired.ID).Error; err != nil {
		t.Fatalf("直改 pay 单过期时间: %v", err)
	}
	status, api = env.Request(t, http.MethodPost,
		"/mall/app/trade/order/"+itoa(idExpired)+"/pay", memberToken,
		map[string]any{"channelCode": "mock"})
	if status != http.StatusConflict || !strings.Contains(api.Msg, "重新下单") ||
		!strings.Contains(api.Msg, "过期") {
		t.Fatalf("已过期 pay 单发起支付应 409 提示过期并重新下单，实际 HTTP %d code %d msg %q",
			status, api.Code, api.Msg)
	}
	mallRow = payReadMallOrder(t, env, idExpired)
	if mallRow.Status != mallmodel.TradeOrderStatusClosed || mallRow.CloseTime == nil ||
		!strings.Contains(mallRow.CloseReason, "支付单已过期") {
		t.Fatalf("已过期 pay 单应关闭 mall 订单 40 并落 close_time/reason：%+v", mallRow)
	}
	if payCountExtensions(t, env, payExpired.ID) != 0 {
		t.Fatalf("过期 pay 单不应再发起支付（extension 应为 0）")
	}
	if got := tradeSKUStock(t, env, adminToken, spuID); got != 5 {
		t.Fatalf("关单应回补库存至 5，实际 %d", got)
	}
}
