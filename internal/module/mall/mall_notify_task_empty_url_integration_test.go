//go:build integration

// mall 支付成功回调任务回归测试（PR #184 审查 P1）：mall 挂单应用
// （app_key=mall，种子 5011）无外部回调端点（OrderNotifyURL/RefundNotifyURL/
// TransferNotifyURL 均为空，支付联动走进程内 OrderSuccessHandler）——支付
// 成功不得产生 notify_url 为空的 pay_notify_task（否则被 fail-closed 无限
// 重试，每分钟写日志并占满扫描批次），也不得产生 pay_notify_log。
package mall_test

import (
	"net/http"
	"testing"

	mallmodel "github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	"github.com/go-quick-code/go-admin-pro/internal/testutil"
)

// TestIntegrationMallPaySuccessSkipsEmptyNotifyTask mall 订单 mock 支付全链路
// 成功（AppPayOrder 自动回调 → 订单已支付 + 积分入账）后，pay_notify_task /
// pay_notify_log 零增长。
func TestIntegrationMallPaySuccessSkipsEmptyNotifyTask(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	memberID, memberToken := payTestEnvMember(t, env, adminToken, "13891009001")
	_, skuID := tradeCreateSaleableSPU(t, env, adminToken, "空回调地址验证商品", "25.00", 5)
	addressID := tradeInsertAddress(t, env, memberID, "空回调会员")
	tradeAddCart(t, env, memberToken, skuID, 1)
	order := tradeCreateOrder(t, env, memberToken, addressID, "空回调订单")
	orderID := int64(order["id"].(float64))
	mallOrder := payReadMallOrder(t, env, orderID)
	if mallOrder.PayOrderID == 0 {
		t.Fatalf("下单后 mall 订单应已挂 pay 单：%+v", mallOrder)
	}

	// mock 渠道发起支付：AppPayOrder 端点内自动回调（spec §4），响应即已支付 10。
	submit := paySubmitOrderPay(t, env, memberToken, orderID, "mock", http.StatusOK)
	if int8(submit["status"].(float64)) != mallmodel.TradeOrderStatusPaid {
		t.Fatalf("mock 发起后应自动回调为已支付 10：%v", submit)
	}

	if got := payReadMallOrder(t, env, orderID).Status; got != mallmodel.TradeOrderStatusPaid {
		t.Fatalf("自动回调后 mall 订单应为已支付 10，实际 %d", got)
	}
	var taskCount, logCount int64
	if err := env.DB.Raw("SELECT COUNT(*) FROM pay_notify_task").Scan(&taskCount).Error; err != nil {
		t.Fatalf("统计回调任务: %v", err)
	}
	if err := env.DB.Raw("SELECT COUNT(*) FROM pay_notify_log").Scan(&logCount).Error; err != nil {
		t.Fatalf("统计回调日志: %v", err)
	}
	if taskCount != 0 || logCount != 0 {
		t.Fatalf("mall 应用回调地址为空不应产生回调任务/日志：任务 %d / 日志 %d", taskCount, logCount)
	}
}
