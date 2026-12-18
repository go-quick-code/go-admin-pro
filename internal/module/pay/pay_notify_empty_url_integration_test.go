//go:build integration

// pay 空回调地址回调任务回归测试（PR #184 审查 P1）：
// 应用未配置回调地址（OrderNotifyURL=""）时，支付成功不得创建永不结束的
// pay_notify_task（notifyURLGuardReason 判空失败会 fail-closed 无限重试，
// 占满扫描批次饿死正常应用回调）。有回调地址时任务照常创建。
package pay_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/go-quick-code/go-admin-pro/internal/testutil"
)

// payCreateAppWithoutNotifyURL 创建未配置任何回调地址的应用（断言成功返回 ID）。
func payCreateAppWithoutNotifyURL(t *testing.T, env *testutil.IntegrationEnv, token, appKey string) payApp {
	t.Helper()
	status, api := env.Request(t, http.MethodPost, "/pay/app", token, map[string]any{
		"appKey": appKey, "name": "空回调地址应用-" + appKey,
	})
	mustOK(t, "创建空回调地址应用 "+appKey, status, api)
	var row struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(api.Data, &row); err != nil || row.ID == 0 {
		t.Fatalf("解析应用响应: %v（data=%s）", err, api.Data)
	}
	return payApp{ID: row.ID, AppKey: appKey}
}

// TestIntegrationPayEmptyOrderNotifyURLSkipsTask 订单回调地址为空：mock 支付
// 成功照常入账（订单 10），但不创建 pay_notify_task / pay_notify_log。
func TestIntegrationPayEmptyOrderNotifyURLSkipsTask(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	admin := env.Login(t, "admin", "123456")
	appRow := payCreateAppWithoutNotifyURL(t, env, admin, "empty-notify-app")
	payBindChannels(t, env, admin, appRow.ID, []string{"mock"})

	order := payCreateOrder(t, env, admin, appRow.AppKey, "MO-EMPTY-NOTIFY", "9.00")
	if url := payStr(order["notifyUrl"]); url != "" {
		t.Fatalf("未配置回调地址时订单 notify_url 应为空，实际 %q", url)
	}
	orderID := payOrderID(t, order)
	status, api := paySubmit(t, env, admin, orderID, "mock")
	mustOK(t, "mock submit", status, api)
	status, api = env.Request(t, http.MethodPost, "/pay/mock/notify", admin, map[string]any{
		"orderId": orderID, "result": "success",
	})
	mustOK(t, "mock 模拟支付成功", status, api)

	if row := payOrderRow(t, env, orderID); row.Status != 10 {
		t.Fatalf("订单应支付成功 10（仅跳过回调任务），实际 %d", row.Status)
	}
	if tasks := payNotifyTasks(t, env, orderID); len(tasks) != 0 {
		t.Fatalf("空回调地址不应创建回调任务，实际 %d 条：%v", len(tasks), tasks)
	}
	var taskCount, logCount int64
	if err := env.DB.Raw("SELECT COUNT(*) FROM pay_notify_task").Scan(&taskCount).Error; err != nil {
		t.Fatalf("统计回调任务: %v", err)
	}
	if err := env.DB.Raw("SELECT COUNT(*) FROM pay_notify_log").Scan(&logCount).Error; err != nil {
		t.Fatalf("统计回调日志: %v", err)
	}
	if taskCount != 0 || logCount != 0 {
		t.Fatalf("空回调地址不应产生回调任务/日志：任务 %d / 日志 %d", taskCount, logCount)
	}
}

// TestIntegrationPayOrderNotifyURLPresentCreatesTask 对照组：订单配置了回调
// 地址时，支付成功仍按原口径创建 1 条 type=1 回调任务且 notify_url 为快照。
func TestIntegrationPayOrderNotifyURLPresentCreatesTask(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	admin := env.Login(t, "admin", "123456")
	const notifyURL = "https://demo.example.com/pay/notify"
	appRow := payCreateAppWithNotifyURL(t, env, admin, "with-notify-app", notifyURL)
	payBindChannels(t, env, admin, appRow.ID, []string{"mock"})

	order := payCreateOrder(t, env, admin, appRow.AppKey, "MO-WITH-NOTIFY", "6.00")
	orderID := payOrderID(t, order)
	status, api := paySubmit(t, env, admin, orderID, "mock")
	mustOK(t, "mock submit", status, api)
	status, api = env.Request(t, http.MethodPost, "/pay/mock/notify", admin, map[string]any{
		"orderId": orderID, "result": "success",
	})
	mustOK(t, "mock 模拟支付成功", status, api)

	tasks := payNotifyTasks(t, env, orderID)
	if len(tasks) != 1 || payNum(tasks[0]["type"]) != 1 {
		t.Fatalf("有回调地址应创建 1 条 type=1 回调任务，实际 %v", tasks)
	}
	if got := payStr(tasks[0]["notifyUrl"]); got != notifyURL {
		t.Fatalf("任务 notify_url 应为下单快照 %q，实际 %q", notifyURL, got)
	}
}

// TestIntegrationRefundEmptyNotifyURLSkipsTask 退款回调地址为空（应用未配置
// RefundNotifyURL 且请求未覆盖）：mock 退款成功照常入账（退款单 10），但不
// 创建 type=2 回调任务。
func TestIntegrationRefundEmptyNotifyURLSkipsTask(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	admin := env.Login(t, "admin", "123456")
	appRow := payCreateAppWithoutNotifyURL(t, env, admin, "empty-refund-notify-app")
	payBindChannels(t, env, admin, appRow.ID, []string{"mock"})

	order := payCreateOrder(t, env, admin, appRow.AppKey, "MO-EMPTY-REFUND", "9.00")
	payMockPayOrder(t, env, admin, payOrderID(t, order))
	status, api := payRefund(t, env, admin, appRow.AppKey, "MO-EMPTY-REFUND", "RF-EMPTY", "2.00")
	mustOK(t, "空回调地址退款", status, api)
	refund := parseJSON(t, string(api.Data))
	refundID := int64(refund["id"].(float64))

	if row := payRefundRow(t, env, refundID); row.Status != 10 || row.NotifyURL != "" {
		t.Fatalf("退款应成功 10 且 notify_url 为空：%+v", row)
	}
	if tasks := payRefundNotifyTasks(t, env, refundID); len(tasks) != 0 {
		t.Fatalf("空回调地址不应创建退款回调任务，实际 %d 条：%v", len(tasks), tasks)
	}
	var taskCount int64
	if err := env.DB.Raw("SELECT COUNT(*) FROM pay_notify_task").Scan(&taskCount).Error; err != nil {
		t.Fatalf("统计回调任务: %v", err)
	}
	if taskCount != 0 {
		t.Fatalf("全流程不应产生任何回调任务，实际 %d 条", taskCount)
	}
}

// TestIntegrationRefundRequestNotifyURLCreatesTask 对照：应用未配置
// RefundNotifyURL 但请求显式传入 notifyUrl 时，退款成功仍按最终地址建 type=2 任务。
func TestIntegrationRefundRequestNotifyURLCreatesTask(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	admin := env.Login(t, "admin", "123456")
	appRow := payCreateAppWithoutNotifyURL(t, env, admin, "override-refund-notify-app")
	payBindChannels(t, env, admin, appRow.ID, []string{"mock"})

	order := payCreateOrder(t, env, admin, appRow.AppKey, "MO-OVERRIDE-REFUND", "9.00")
	payMockPayOrder(t, env, admin, payOrderID(t, order))
	const notifyURL = "https://merchant.example.com/refund-hook"
	status, api := env.Request(t, http.MethodPost, "/pay/refund/create", admin, map[string]any{
		"appKey": appRow.AppKey, "merchantOrderId": "MO-OVERRIDE-REFUND",
		"merchantRefundId": "RF-OVERRIDE", "refundPrice": "2.00", "notifyUrl": notifyURL,
	})
	mustOK(t, "显式回调地址退款", status, api)
	refund := parseJSON(t, string(api.Data))
	refundID := int64(refund["id"].(float64))

	tasks := payRefundNotifyTasks(t, env, refundID)
	if len(tasks) != 1 || payNum(tasks[0]["type"]) != 2 {
		t.Fatalf("显式回调地址应创建 1 条 type=2 退款任务，实际 %v", tasks)
	}
	if got := payStr(tasks[0]["notifyUrl"]); got != notifyURL {
		t.Fatalf("任务 notify_url 应为 %q，实际 %q", notifyURL, got)
	}
}

// TestIntegrationTransferEmptyNotifyURLSkipsTask 转账回调地址为空（应用未
// 配置 TransferNotifyURL 且请求未覆盖）：mock 转账成功照常落单，但不创建
// type=3 回调任务。
func TestIntegrationTransferEmptyNotifyURLSkipsTask(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	admin := env.Login(t, "admin", "123456")
	appRow := payCreateAppWithoutNotifyURL(t, env, admin, "empty-transfer-notify-app")

	row := payCreateTransfer(t, env, admin, appRow.AppKey, "MT-EMPTY-NOTIFY", "mock", "external-account", "3.00")
	transferID := payNum(row["id"])
	var tasksCount int64
	if err := env.DB.Raw(
		"SELECT COUNT(*) FROM pay_notify_task WHERE type = 3 AND data_id = ?", transferID,
	).Scan(&tasksCount).Error; err != nil {
		t.Fatalf("统计转账回调任务: %v", err)
	}
	if tasksCount != 0 {
		t.Fatalf("空回调地址不应创建转账回调任务，实际 %d 条", tasksCount)
	}
	if tasks := payNotifyTasksByData(t, env, transferID); len(tasks) != 0 {
		t.Fatalf("空回调地址不应产生任何回调任务，实际 %v", tasks)
	}
}

// TestIntegrationTransferRequestNotifyURLCreatesTask 对照：应用未配置
// TransferNotifyURL 但请求显式传入 notifyUrl 时，转账成功仍建 type=3 任务。
func TestIntegrationTransferRequestNotifyURLCreatesTask(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	admin := env.Login(t, "admin", "123456")
	appRow := payCreateAppWithoutNotifyURL(t, env, admin, "override-transfer-notify-app")
	const notifyURL = "https://merchant.example.com/transfer-hook"
	status, api := env.Request(t, http.MethodPost, "/pay/transfer/create", admin, map[string]any{
		"appKey": appRow.AppKey, "merchantTransferId": "MT-OVERRIDE-NOTIFY",
		"channelCode": "mock", "subject": "显式回调地址转账", "price": "3.00",
		"userAccount": "external-account", "userName": "测试收款人", "notifyUrl": notifyURL,
	})
	mustOK(t, "显式回调地址转账", status, api)
	row := parseJSON(t, string(api.Data))
	transferID := payNum(row["id"])

	var rows []map[string]any
	if err := env.DB.Raw(
		"SELECT id, type, notify_url AS notifyUrl FROM pay_notify_task WHERE type = 3 AND data_id = ?", transferID,
	).Scan(&rows).Error; err != nil {
		t.Fatalf("查转账回调任务: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("显式回调地址应创建 1 条 type=3 转账任务，实际 %d 条", len(rows))
	}
	if got := payStr(rows[0]["notifyUrl"]); got != notifyURL {
		t.Fatalf("任务 notify_url 应为 %q，实际 %q", notifyURL, got)
	}
}
