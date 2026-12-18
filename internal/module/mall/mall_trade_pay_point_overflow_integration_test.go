//go:build integration

// mall 支付成功联动积分溢出降级与错误文案集成测试（issue #189，
// docs/mall-review-followup-spec.md §2/§5.1）：
//   - 奖励积分计算溢出（实付整数元 × 每元积分 > MaxInt32）：mock 回调成功，
//     订单已支付、不写该笔流水、余额不变，并记录服务端告警日志；
//   - 会员积分余额累加溢出（余额 + 本次变动 > MaxInt32）：同上降级跳过；
//   - 非溢出联动错误（会员不存在等）仍向上返回并回滚整笔支付认领事务；
//   - 联动返回给支付调用方的所有错误文案不含 SO 订单号，订单号只进服务端日志。
package mall_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"

	mallmodel "github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	paydto "github.com/go-quick-code/go-admin-pro/internal/module/pay/dto"
	paymodel "github.com/go-quick-code/go-admin-pro/internal/module/pay/model"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/tenant"
	"github.com/go-quick-code/go-admin-pro/internal/testutil"
)

// captureSlog 临时替换包级默认 logger 为写入 buffer 的文本 handler：
// HandlePaySuccess 用包级 slog.Warn 记录服务端告警，测试据此断言订单号/
// 会员/金额等上下文；用例串行执行（集成基座不支持 t.Parallel）。
func captureSlog(t *testing.T, level slog.Level) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// payCreatePendingExtension 为待支付 pay 单创建一条处理中的支付发起
// （真实渠道「已发起、回调未到达」同形；直接调 MockNotifyOrder 需要它）。
func payCreatePendingExtension(t *testing.T, env *testutil.IntegrationEnv, memberID, payOrderID int64) {
	t.Helper()
	if _, err := env.App.Pay.SubmitOrder(payTenantCtx(memberID, tenant.DefaultID), &paydto.OrderSubmitReq{
		OrderID: payOrderID, ChannelCode: "mock",
	}, "127.0.0.1"); err != nil {
		t.Fatalf("创建在途支付发起: %v", err)
	}
}

// TestIntegrationTradePayFailureMessageOmitsOrderNo 联动失败返回给支付调用方
// 的错误文案不含 SO 订单号（金额不一致与订单状态已变更两条路径），但服务端
// 日志保留订单号上下文；联动失败整笔回滚（pay 单/订单状态不变、无积分入账）。
func TestIntegrationTradePayFailureMessageOmitsOrderNo(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	memberID, memberToken := payTestEnvMember(t, env, adminToken, "13891009101")
	_, skuID := tradeCreateSaleableSPU(t, env, adminToken, "联动文案商品", "10.00", 5)
	addressID := tradeInsertAddress(t, env, memberID, "收货人")

	tradeAddCart(t, env, memberToken, skuID, 1)
	order := tradeCreateOrder(t, env, memberToken, addressID, "文案检查")
	orderID := int64(order["id"].(float64))
	soNo := order["no"].(string)
	payOrder := payFindPayOrder(t, env, soNo)
	payCreatePendingExtension(t, env, memberID, payOrder.ID)

	logs := captureSlog(t, slog.LevelWarn)
	payCtx := payTenantCtx(memberID, tenant.DefaultID)

	// 路径 1：支付单金额与商城订单实付不一致 → 联动中止、整笔回滚。
	if err := env.DB.Exec("UPDATE pay_order SET price = ? WHERE id = ?", "1.00", payOrder.ID).Error; err != nil {
		t.Fatalf("直改 pay 单金额: %v", err)
	}
	_, err := env.App.Pay.MockNotifyOrder(payCtx, &paydto.MockNotifyReq{OrderID: payOrder.ID, Result: "success"})
	if err == nil {
		t.Fatalf("金额不一致回调应失败")
	}
	if strings.Contains(err.Error(), soNo) {
		t.Fatalf("联动失败错误文案不应含 SO 订单号 %q，实际 %q", soNo, err.Error())
	}
	if got := payReadMallOrder(t, env, orderID); got.Status != mallmodel.TradeOrderStatusPending {
		t.Fatalf("金额不一致回滚后 mall 订单应待支付，实际 %d", got.Status)
	}
	if got := payFindPayOrder(t, env, soNo); got.Status != paymodel.OrderStatusPending {
		t.Fatalf("金额不一致回滚后 pay 单应待支付，实际 %d", got.Status)
	}
	if !strings.Contains(logs.String(), soNo) {
		t.Fatalf("服务端日志应保留订单号 %q 上下文，实际 %q", soNo, logs.String())
	}

	// 还原金额后取消订单，走路径 2：订单状态已变更 → 联动拒绝、整笔回滚。
	if err := env.DB.Exec("UPDATE pay_order SET price = ? WHERE id = ?", "10.00", payOrder.ID).Error; err != nil {
		t.Fatalf("还原 pay 单金额: %v", err)
	}
	status, api := env.Request(t, http.MethodPost,
		"/mall/app/trade/order/"+itoa(orderID)+"/cancel", memberToken,
		map[string]any{"reason": "不想要了"})
	mustOK(t, "取消订单", status, api)

	_, err = env.App.Pay.MockNotifyOrder(payCtx, &paydto.MockNotifyReq{OrderID: payOrder.ID, Result: "success"})
	if err == nil {
		t.Fatalf("已取消订单回调应失败")
	}
	if strings.Contains(err.Error(), soNo) {
		t.Fatalf("联动失败错误文案不应含 SO 订单号 %q，实际 %q", soNo, err.Error())
	}
	if got := payReadMallOrder(t, env, orderID); got.Status != mallmodel.TradeOrderStatusCanceled {
		t.Fatalf("状态守卫回滚后 mall 订单应留已取消，实际 %d", got.Status)
	}
	if got := payFindPayOrder(t, env, soNo); got.Status != paymodel.OrderStatusPending {
		t.Fatalf("状态守卫回滚后 pay 单应待支付，实际 %d", got.Status)
	}
	if payCountPointRecords(t, env, memberID) != 0 || payMemberPointBalance(t, env, memberID) != 0 {
		t.Fatalf("联动回滚后不应产生积分流水/余额")
	}
	if logs := logs.String(); !strings.Contains(logs, soNo) {
		t.Fatalf("服务端日志应保留订单号 %q 上下文，实际 %q", soNo, logs)
	}
}

// TestIntegrationTradePayRewardPointsOverflowSkipped 奖励积分计算溢出降级：
// 实付整数元 × 每元积分超出有符号 32 位上限时，mock 回调仍成功（订单已
// 支付、pay 单成功），跳过该笔积分流水（不写流水、余额不变），并记录含
// 订单号/会员/实付金额/积分上下文的告警日志。
func TestIntegrationTradePayRewardPointsOverflowSkipped(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	memberID, memberToken := payTestEnvMember(t, env, adminToken, "13891009102")

	// 每元 1000 积分 + 实付 ¥2,147,500.00：2,147,500 × 1000 = 2,147,500,000
	// > MaxInt32（2,147,483,647），触发奖励积分计算溢出。
	status, api := env.Request(t, http.MethodPut, "/mall/point-config", adminToken, map[string]any{"pointPerYuan": 1000})
	mustOK(t, "配置积分比例", status, api)

	_, skuID := tradeCreateSaleableSPU(t, env, adminToken, "奖励溢出商品", "2147500.00", 5)
	addressID := tradeInsertAddress(t, env, memberID, "收货人")
	tradeAddCart(t, env, memberToken, skuID, 1)
	order := tradeCreateOrder(t, env, memberToken, addressID, "奖励溢出")
	orderID := int64(order["id"].(float64))
	soNo := order["no"].(string)

	logs := captureSlog(t, slog.LevelWarn)
	submit := paySubmitOrderPay(t, env, memberToken, orderID, "mock", http.StatusOK)
	if int8(submit["status"].(float64)) != mallmodel.TradeOrderStatusPaid {
		t.Fatalf("奖励积分溢出时 mock 支付仍应成功 status=10：%s", submit)
	}
	if got := payReadMallOrder(t, env, orderID); got.Status != mallmodel.TradeOrderStatusPaid {
		t.Fatalf("奖励积分溢出时订单应已支付 10，实际 %d", got.Status)
	}
	if got := payFindPayOrder(t, env, soNo); got.Status != paymodel.OrderStatusSuccess {
		t.Fatalf("奖励积分溢出时 pay 单应成功 10，实际 %d", got.Status)
	}
	if payCountPointRecords(t, env, memberID) != 0 || payMemberPointBalance(t, env, memberID) != 0 {
		t.Fatalf("奖励积分溢出应跳过该笔流水且余额不变（0）")
	}
	logText := logs.String()
	for _, want := range []string{soNo, "memberID=" + strconv.FormatInt(memberID, 10), "2147500.00", "2147483647"} {
		if !strings.Contains(logText, want) {
			t.Fatalf("告警日志应包含 %q，实际 %q", want, logText)
		}
	}
}

// payCountOrderPayPointRecords 统计某订单的 order_pay 积分流水数（DB 侧自证）。
func payCountOrderPayPointRecords(t *testing.T, env *testutil.IntegrationEnv, memberID, orderID int64) int64 {
	t.Helper()
	ctx := tenant.WithTenantID(context.Background(), tenant.DefaultID)
	var count int64
	if err := env.DB.WithContext(ctx).Model(&mallmodel.MemberPointRecord{}).
		Where("user_id = ? AND biz_type = ? AND biz_id = ?",
			memberID, mallmodel.MemberPointBizOrderPay, orderID).
		Count(&count).Error; err != nil {
		t.Fatalf("统计订单支付积分流水: %v", err)
	}
	return count
}

// TestIntegrationTradePayBalanceOverflowSkipped 会员积分余额累加溢出降级：
// 现有余额 + 本次支付奖励 > MaxInt32 时，mock 回调仍成功（订单已支付、pay
// 单成功），不写该笔流水、余额保持不变，并记录含订单号/会员/金额与积分
// 余额上下文的告警日志。
func TestIntegrationTradePayBalanceOverflowSkipped(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	memberID, memberToken := payTestEnvMember(t, env, adminToken, "13891009103")

	// 合法入口把余额调到 MaxInt32 - 7 = 2147483640（已有 1 条 admin_adjust 流水）。
	const startBalance = 2147483640
	status, api := mallAdjustPoint(t, env, adminToken, memberID, startBalance, "接近上限")
	mustOK(t, "调整余额接近上限", status, api)

	_, skuID := tradeCreateSaleableSPU(t, env, adminToken, "余额溢出商品", "10.00", 5)
	addressID := tradeInsertAddress(t, env, memberID, "收货人")
	tradeAddCart(t, env, memberToken, skuID, 1)
	order := tradeCreateOrder(t, env, memberToken, addressID, "余额溢出")
	orderID := int64(order["id"].(float64))
	soNo := order["no"].(string)

	logs := captureSlog(t, slog.LevelWarn)
	submit := paySubmitOrderPay(t, env, memberToken, orderID, "mock", http.StatusOK)
	if int8(submit["status"].(float64)) != mallmodel.TradeOrderStatusPaid {
		t.Fatalf("余额溢出时 mock 支付仍应成功 status=10：%s", submit)
	}
	if got := payReadMallOrder(t, env, orderID); got.Status != mallmodel.TradeOrderStatusPaid {
		t.Fatalf("余额溢出时订单应已支付 10，实际 %d", got.Status)
	}
	if got := payFindPayOrder(t, env, soNo); got.Status != paymodel.OrderStatusSuccess {
		t.Fatalf("余额溢出时 pay 单应成功 10，实际 %d", got.Status)
	}
	if got := payMemberPointBalance(t, env, memberID); got != startBalance {
		t.Fatalf("余额溢出时余额应保持不变 %d，实际 %d", startBalance, got)
	}
	if payCountPointRecords(t, env, memberID) != 1 {
		t.Fatalf("余额溢出不应新增流水（仅保留调整那 1 条），实际 %d", payCountPointRecords(t, env, memberID))
	}
	if payCountOrderPayPointRecords(t, env, memberID, orderID) != 0 {
		t.Fatalf("余额溢出不应写该订单的 order_pay 流水")
	}
	assertPointReplay(t, env, adminToken, memberID, startBalance)

	logText := logs.String()
	for _, want := range []string{
		soNo, "memberID=" + strconv.FormatInt(memberID, 10),
		"2147483640", "2147483647", "point=10",
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("告警日志应包含 %q，实际 %q", want, logText)
		}
	}
}

// TestIntegrationTradePayNonOverflowErrorRollsBack 非溢出联动错误（会员不
// 存在）仍向上返回错误并回滚整笔支付认领事务：订单保持待支付、pay 单保持
// 待支付、不写积分流水；错误文案不含 SO 订单号，服务端日志保留订单号。
func TestIntegrationTradePayNonOverflowErrorRollsBack(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	memberID, memberToken := payTestEnvMember(t, env, adminToken, "13891009104")
	_, skuID := tradeCreateSaleableSPU(t, env, adminToken, "非溢出错误商品", "10.00", 5)
	addressID := tradeInsertAddress(t, env, memberID, "收货人")

	tradeAddCart(t, env, memberToken, skuID, 1)
	order := tradeCreateOrder(t, env, memberToken, addressID, "会员不存在")
	orderID := int64(order["id"].(float64))
	soNo := order["no"].(string)
	payOrder := payFindPayOrder(t, env, soNo)
	payCreatePendingExtension(t, env, memberID, payOrder.ID)

	// 软删会员：积分入账锁会员行落空 → 非溢出错误（只有溢出哨兵才跳过）。
	if err := env.DB.Exec("UPDATE member_user SET deleted_at = NOW() WHERE id = ?", memberID).Error; err != nil {
		t.Fatalf("软删会员: %v", err)
	}

	logs := captureSlog(t, slog.LevelWarn)
	_, err := env.App.Pay.MockNotifyOrder(payTenantCtx(memberID, tenant.DefaultID),
		&paydto.MockNotifyReq{OrderID: payOrder.ID, Result: "success"})
	if err == nil {
		t.Fatalf("会员不存在时联动应返回错误并回滚")
	}
	if strings.Contains(err.Error(), soNo) {
		t.Fatalf("联动失败错误文案不应含 SO 订单号 %q，实际 %q", soNo, err.Error())
	}
	if !strings.Contains(logs.String(), soNo) {
		t.Fatalf("服务端日志应保留订单号 %q 上下文，实际 %q", soNo, logs.String())
	}
	if got := payFindPayOrder(t, env, soNo); got.Status != paymodel.OrderStatusPending {
		t.Fatalf("非溢出错误回滚后 pay 单应待支付 0，实际 %d", got.Status)
	}
	if got := payReadMallOrder(t, env, orderID); got.Status != mallmodel.TradeOrderStatusPending {
		t.Fatalf("非溢出错误回滚后 mall 订单应待支付 0，实际 %d", got.Status)
	}
	if payCountPointRecords(t, env, memberID) != 0 {
		t.Fatalf("非溢出错误回滚后不应有积分流水")
	}
}
