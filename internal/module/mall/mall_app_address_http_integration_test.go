//go:build integration

// mall C 端收货地址 HTTP 集成测试（规格 §4 C 端地址维护；T6 收口补口）：
//   - 首地址自动默认；显式设默认互斥清旧（单会员至多一个 is_default=1）；
//   - 默认置顶排序；更新；删除（软删）；删默认自动顶位最早剩余（保结算页
//     「默认地址非空集」语义）；
//   - 上限 20（409）；越权矩阵 404（跨会员不泄露存在性）；
//   - 输入校验（联系人/手机号/省市区/详址非空与列宽，手机号复用会员口径）。
package mall_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/go-quick-code/go-admin-pro/internal/testutil"
)

// appAddrBody 构造合法地址请求体（name 后缀保证断言可区分）。
func appAddrBody(name string, isDefault int8) map[string]any {
	return map[string]any{
		"receiverName":   "收件人-" + name,
		"receiverMobile": "13800001111",
		"province":       "浙江省",
		"city":           "杭州市",
		"district":       "西湖区",
		"detail":         "文一西路 " + name + " 号",
		"isDefault":      isDefault,
	}
}

// appCreateAddress 新增地址并返回落库 ID。
func appCreateAddress(t *testing.T, env *testutil.IntegrationEnv, token string, body map[string]any) int64 {
	t.Helper()
	status, api := env.Request(t, http.MethodPost, "/mall/app/address", token, body)
	if status != http.StatusOK || api.Code != 0 {
		t.Fatalf("新增地址：HTTP %d code %d msg %q", status, api.Code, api.Msg)
	}
	var data struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(api.Data, &data); err != nil || data.ID <= 0 {
		t.Fatalf("新增地址响应缺少 id：%s（err=%v）", api.Data, err)
	}
	return data.ID
}

// appAddressList 取我的地址列表（默认置顶）。
func appAddressList(t *testing.T, env *testutil.IntegrationEnv, token string) []map[string]any {
	t.Helper()
	status, api := env.Request(t, http.MethodGet, "/mall/app/address", token, nil)
	if status != http.StatusOK || api.Code != 0 {
		t.Fatalf("地址列表：HTTP %d code %d msg %q", status, api.Code, api.Msg)
	}
	var list []map[string]any
	if err := json.Unmarshal(api.Data, &list); err != nil {
		t.Fatalf("解析地址列表: %v（data=%s）", err, api.Data)
	}
	return list
}

// appDefaultID 从列表取默认地址 ID（无默认返回 0）。
func appDefaultID(t *testing.T, env *testutil.IntegrationEnv, token string) int64 {
	t.Helper()
	for _, m := range appAddressList(t, env, token) {
		if v, _ := m["isDefault"].(float64); v == 1 {
			id, _ := m["id"].(float64)
			return int64(id)
		}
	}
	return 0
}

// appRegisterOK 注册新会员并断言成功（返回令牌）——地址用例前置。
func appRegisterOK(t *testing.T, env *testutil.IntegrationEnv, mobile string) string {
	t.Helper()
	status, api := appRegister(t, env, map[string]any{
		"mobile": mobile, "password": "pass123456", "nickname": "地址会员",
	})
	if status != http.StatusOK || api.Code != 0 {
		t.Fatalf("注册 %s：HTTP %d code %d msg %q", mobile, status, api.Code, api.Msg)
	}
	token, _ := appAuth(t, api)
	return token
}

// TestIntegrationAppAddressCRUD 全生命周期：首地址自动默认 → 显式默认互斥
// 清旧 → 更新设默认 → 删默认顶位最早剩余 → 删非默认不动默认 → 全删清空 →
// 已删地址 404。
func TestIntegrationAppAddressCRUD(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := appRegisterOK(t, env, "13890001021")

	if list := appAddressList(t, env, token); len(list) != 0 {
		t.Fatalf("新会员地址列表应为空，实际 %d 条", len(list))
	}

	id1 := appCreateAddress(t, env, token, appAddrBody("one", 0))
	if got := appDefaultID(t, env, token); got != id1 {
		t.Fatalf("首地址应自动默认：want %d got %d", id1, got)
	}
	id2 := appCreateAddress(t, env, token, appAddrBody("two", 1))
	if got := appDefaultID(t, env, token); got != id2 {
		t.Fatalf("显式默认应清旧：want %d got %d", id2, got)
	}

	// 更新 #1 并设默认：互斥后默认回到 #1。
	status, api := env.Request(t, http.MethodPut, fmt.Sprintf("/mall/app/address/%d", id1), token, appAddrBody("one-upd", 1))
	if status != http.StatusOK || api.Code != 0 {
		t.Fatalf("更新地址：HTTP %d code %d msg %q", status, api.Code, api.Msg)
	}
	if got := appDefaultID(t, env, token); got != id1 {
		t.Fatalf("更新设默认后默认应回 #1：want %d got %d", id1, got)
	}

	// 删默认（#1）→ 剩余 #2 自动顶位；删 #2（非默认）→ 全删清空。
	status, _ = env.Request(t, http.MethodDelete, fmt.Sprintf("/mall/app/address/%d", id1), token, nil)
	if status != http.StatusOK {
		t.Fatalf("删默认地址：HTTP %d", status)
	}
	if got := appDefaultID(t, env, token); got != id2 {
		t.Fatalf("删默认后应顶位最早剩余：want %d got %d", id2, got)
	}
	status, _ = env.Request(t, http.MethodDelete, fmt.Sprintf("/mall/app/address/%d", id2), token, nil)
	if status != http.StatusOK {
		t.Fatalf("删非默认地址：HTTP %d", status)
	}
	if got := appDefaultID(t, env, token); got != 0 {
		t.Fatalf("全删后应无默认，实际 %d", got)
	}

	// 已删地址设默认 404（软删不泄露存在性）。
	status, _ = env.Request(t, http.MethodPut, fmt.Sprintf("/mall/app/address/%d/default", id2), token, nil)
	if status != http.StatusNotFound {
		t.Fatalf("已删地址设默认：HTTP %d，期望 404", status)
	}
}

// TestIntegrationAppAddressOwnershipAndValidation 越权 404 矩阵 + 输入校验
// + 上限 20。
func TestIntegrationAppAddressOwnershipAndValidation(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	tokenA := appRegisterOK(t, env, "13890001022")
	tokenB := appRegisterOK(t, env, "13890001023")

	idA := appCreateAddress(t, env, tokenA, appAddrBody("a", 0))

	// B 对 A 的地址读写删一律 404（跨会员不泄露存在性）。
	for _, tc := range []struct {
		method, path string
		body         map[string]any
	}{{http.MethodPut, fmt.Sprintf("/mall/app/address/%d", idA), appAddrBody("hijack", 0)},
		{http.MethodPut, fmt.Sprintf("/mall/app/address/%d/default", idA), nil},
		{http.MethodDelete, fmt.Sprintf("/mall/app/address/%d", idA), nil}} {
		status, _ := env.Request(t, tc.method, tc.path, tokenB, tc.body)
		if status != http.StatusNotFound {
			t.Fatalf("越权 %s %s：HTTP %d，期望 404", tc.method, tc.path, status)
		}
	}
	if list := appAddressList(t, env, tokenB); len(list) != 0 {
		t.Fatalf("B 列表不应看到 A 的地址，实际 %d 条", len(list))
	}

	// 输入校验：空详址 / 坏手机号 / 缺城市 一律 400。
	for name, body := range map[string]map[string]any{
		"空详址":  {"receiverName": "x", "receiverMobile": "13800001111", "province": "p", "city": "c", "district": "d", "detail": ""},
		"坏手机号": {"receiverName": "x", "receiverMobile": "138", "province": "p", "city": "c", "district": "d", "detail": "ok"},
		"缺城市":  {"receiverName": "x", "receiverMobile": "13800001111", "province": "p", "city": "", "district": "d", "detail": "ok"},
	} {
		status, _ := env.Request(t, http.MethodPost, "/mall/app/address", tokenA, body)
		if status != http.StatusBadRequest {
			t.Fatalf("%s：HTTP %d，期望 400", name, status)
		}
	}

	// 上限 20：A 已有 1 条，补到 20 条后第 21 条 409。
	for i := 2; i <= 20; i++ {
		appCreateAddress(t, env, tokenA, appAddrBody(fmt.Sprintf("cap%d", i), 0))
	}
	status, api := env.Request(t, http.MethodPost, "/mall/app/address", tokenA, appAddrBody("cap21", 0))
	if status != http.StatusConflict {
		t.Fatalf("第 21 条：HTTP %d code %d msg %q，期望 409", status, api.Code, api.Msg)
	}
}

// TestIntegrationAppAddressIsDefaultValidation 地址新增/更新 isDefault 枚举
// 校验：只收 0/1，非法值 400 点名值与期望且不落库。
func TestIntegrationAppAddressIsDefaultValidation(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := appRegisterOK(t, env, "13890001024")

	for _, bad := range []int8{2, -1} {
		status, api := env.Request(t, http.MethodPost, "/mall/app/address", token, appAddrBody("bad", bad))
		if status != http.StatusBadRequest || api.Code != 400 {
			t.Fatalf("新增 isDefault=%d：HTTP %d code %d msg %q，期望 400", bad, status, api.Code, api.Msg)
		}
		want := fmt.Sprintf("isDefault %d 不合法：期望 0 否 / 1 是", bad)
		if !strings.Contains(api.Msg, want) {
			t.Fatalf("新增 isDefault=%d 文案应含 %q，实际 %q", bad, want, api.Msg)
		}
	}
	if list := appAddressList(t, env, token); len(list) != 0 {
		t.Fatalf("非法 isDefault 新增不应落库，实际 %d 条", len(list))
	}

	id := appCreateAddress(t, env, token, appAddrBody("valid", 0))
	status, api := env.Request(t, http.MethodPut, fmt.Sprintf("/mall/app/address/%d", id), token, appAddrBody("hijack", 2))
	if status != http.StatusBadRequest || api.Code != 400 {
		t.Fatalf("更新 isDefault=2：HTTP %d code %d msg %q，期望 400", status, api.Code, api.Msg)
	}
	if want := "isDefault 2 不合法：期望 0 否 / 1 是"; !strings.Contains(api.Msg, want) {
		t.Fatalf("更新 isDefault=2 文案应含 %q，实际 %q", want, api.Msg)
	}
	list := appAddressList(t, env, token)
	if len(list) != 1 || list[0]["receiverName"] != "收件人-valid" || list[0]["isDefault"] != float64(1) {
		t.Fatalf("非法 isDefault 更新不应落库：%v", list)
	}
}

// addrAsyncResult 是并发请求的结果（不依赖 testing.T，安全在 goroutine 内使用）。
type addrAsyncResult struct {
	status int
	api    testutil.APIResponse
	err    error
}

// appAddrRequestAsync 并发安全地发起一次地址接口请求。
func appAddrRequestAsync(env *testutil.IntegrationEnv, method, path, token string, body any) addrAsyncResult {
	raw, err := json.Marshal(body)
	if err != nil {
		return addrAsyncResult{err: err}
	}
	req, err := http.NewRequest(method, env.APIPrefixURL(path), bytes.NewReader(raw))
	if err != nil {
		return addrAsyncResult{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := env.Server.Client().Do(req)
	if err != nil {
		return addrAsyncResult{err: err}
	}
	defer resp.Body.Close()
	var api testutil.APIResponse
	if err := json.NewDecoder(resp.Body).Decode(&api); err != nil {
		return addrAsyncResult{err: err}
	}
	return addrAsyncResult{status: resp.StatusCode, api: api}
}

// TestIntegrationAppAddressConcurrentCreateSingleDefault 并发新增首地址：
// 行锁串行化后每条都成功，但只有最早一条成为默认地址（至多一个默认）。
func TestIntegrationAppAddressConcurrentCreateSingleDefault(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := appRegisterOK(t, env, "13890001025")

	const n = 6
	start := make(chan struct{})
	results := make(chan addrAsyncResult, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results <- appAddrRequestAsync(env, http.MethodPost, "/mall/app/address", token,
				appAddrBody(fmt.Sprintf("race%d", i), 0))
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	for res := range results {
		if res.err != nil {
			t.Fatalf("并发新增地址请求失败：%v", res.err)
		}
		if res.status != http.StatusOK || res.api.Code != 0 {
			t.Fatalf("并发新增地址：HTTP %d code %d msg %q，期望 200/0", res.status, res.api.Code, res.api.Msg)
		}
	}
	list := appAddressList(t, env, token)
	if len(list) != n {
		t.Fatalf("并发新增应落库 %d 条，实际 %d 条", n, len(list))
	}
	defaults := 0
	for _, row := range list {
		if row["isDefault"] == float64(1) {
			defaults++
		}
	}
	if defaults != 1 {
		t.Fatalf("并发新增后应恰有 1 条默认地址，实际 %d 条：%v", defaults, list)
	}
}

// TestIntegrationAppAddressConcurrentCreateLimit 上限 20 的并发防线：已有
// 19 条时并发新增 4 条，应恰 1 条成功、3 条 409，总数不超 20。
func TestIntegrationAppAddressConcurrentCreateLimit(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := appRegisterOK(t, env, "13890001026")

	for i := 1; i <= 19; i++ {
		appCreateAddress(t, env, token, appAddrBody(fmt.Sprintf("pre%d", i), 0))
	}
	const n = 4
	start := make(chan struct{})
	results := make(chan addrAsyncResult, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results <- appAddrRequestAsync(env, http.MethodPost, "/mall/app/address", token,
				appAddrBody(fmt.Sprintf("over%d", i), 0))
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	ok, conflict := 0, 0
	for res := range results {
		if res.err != nil {
			t.Fatalf("并发新增超限请求失败：%v", res.err)
		}
		switch {
		case res.status == http.StatusOK && res.api.Code == 0:
			ok++
		case res.status == http.StatusConflict && res.api.Code == 409:
			conflict++
		default:
			t.Fatalf("并发新增超限：HTTP %d code %d msg %q，期望 200 或 409", res.status, res.api.Code, res.api.Msg)
		}
	}
	if ok != 1 || conflict != n-1 {
		t.Fatalf("上限并发应恰 1 成功 %d 冲突，实际 %d 成功 %d 冲突", n-1, ok, conflict)
	}
	if list := appAddressList(t, env, token); len(list) != 20 {
		t.Fatalf("并发后地址总数应为 20，实际 %d", len(list))
	}
}

// TestIntegrationAppAddressConcurrentDeleteAndSetDefault 并发删默认地址与
// 设另一地址为默认：锁串行化后两种交错结果一致——最终恰 1 条默认且为设默认
// 的目标地址，不出现双默认或默认丢失。
func TestIntegrationAppAddressConcurrentDeleteAndSetDefault(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	token := appRegisterOK(t, env, "13890001027")

	id1 := appCreateAddress(t, env, token, appAddrBody("d1", 0))
	id2 := appCreateAddress(t, env, token, appAddrBody("d2", 0))
	id3 := appCreateAddress(t, env, token, appAddrBody("d3", 0))
	if got := appDefaultID(t, env, token); got != id1 {
		t.Fatalf("首地址应默认：want %d got %d", id1, got)
	}

	start := make(chan struct{})
	results := make(chan addrAsyncResult, 2)
	go func() {
		<-start
		results <- appAddrRequestAsync(env, http.MethodDelete, fmt.Sprintf("/mall/app/address/%d", id1), token, map[string]any{})
	}()
	go func() {
		<-start
		results <- appAddrRequestAsync(env, http.MethodPut, fmt.Sprintf("/mall/app/address/%d/default", id3), token, map[string]any{})
	}()
	close(start)
	for i := 0; i < 2; i++ {
		res := <-results
		if res.err != nil {
			t.Fatalf("并发删/设默认请求失败：%v", res.err)
		}
		if res.status != http.StatusOK || res.api.Code != 0 {
			t.Fatalf("并发删/设默认：HTTP %d code %d msg %q，期望 200/0", res.status, res.api.Code, res.api.Msg)
		}
	}

	list := appAddressList(t, env, token)
	if len(list) != 2 {
		t.Fatalf("删 1 条后应剩 2 条地址，实际 %d：%v", len(list), list)
	}
	defaults := 0
	var defaultID int64
	for _, row := range list {
		if row["isDefault"] == float64(1) {
			defaults++
			defaultID = int64(row["id"].(float64))
		}
	}
	if defaults != 1 || defaultID != id3 {
		t.Fatalf("并发删默认+设默认后应恰 1 条默认且为 id=%d，实际默认 %d 条 id=%d（id2=%d）：%v",
			id3, defaults, defaultID, id2, list)
	}
}

// appAddressViewKeys 是 C 端地址视图的完整字段集（规格 §5.2：id/
// receiverName/receiverMobile/province/city/district/detail/isDefault）。
var appAddressViewKeys = []string{
	"id", "receiverName", "receiverMobile", "province", "city", "district", "detail", "isDefault",
}

// assertAppAddressViewKeys 断言地址视图字段集恰好为 8 个，不含
// tenantId/userId/审计字段/软删字段等任何内部字段。
func assertAppAddressViewKeys(t *testing.T, phase string, row map[string]any) {
	t.Helper()
	got := make([]string, 0, len(row))
	for k := range row {
		got = append(got, k)
	}
	sort.Strings(got)
	want := append([]string(nil), appAddressViewKeys...)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s 地址视图字段应为 %v，实际 %v（完整响应：%v）", phase, want, got, row)
	}
	for _, forbidden := range []string{"tenantId", "userId", "createTime", "updateTime", "creator", "updater", "deletedAt"} {
		if _, ok := row[forbidden]; ok {
			t.Fatalf("%s 地址视图不得包含 %q：%v", phase, forbidden, row)
		}
	}
}

// TestIntegrationAppAddressViewNarrowed C 端地址列表与新增仅返回地址视图
// 字段（规格 §5.2）：字段集恰为 id/receiverName/receiverMobile/province/city/
// district/detail/isDefault，不含 tenantId/userId/审计/软删字段；列表与新增
// 响应一致，且与结算页默认地址视图字段值一致。
func TestIntegrationAppAddressViewNarrowed(t *testing.T) {
	env := testutil.NewIntegrationEnv(t)
	adminToken := env.Login(t, "admin", "123456")
	token := appRegisterOK(t, env, "13890001028")

	// 新增响应：地址视图收窄。
	status, api := env.Request(t, http.MethodPost, "/mall/app/address", token, appAddrBody("view", 1))
	if status != http.StatusOK || api.Code != 0 {
		t.Fatalf("新增地址：HTTP %d code %d msg %q", status, api.Code, api.Msg)
	}
	created := parseJSON(t, string(api.Data))
	assertAppAddressViewKeys(t, "新增", created)
	if created["receiverName"] != "收件人-view" || created["receiverMobile"] != "13800001111" ||
		created["province"] != "浙江省" || created["city"] != "杭州市" ||
		created["district"] != "西湖区" || created["detail"] != "文一西路 view 号" ||
		created["isDefault"] != float64(1) || created["id"] == nil || created["id"].(float64) <= 0 {
		t.Fatalf("新增地址视图字段值不符：%v", created)
	}

	// 列表响应：同样的地址视图；仅一条，与新增响应字段值一致。
	list := appAddressList(t, env, token)
	if len(list) != 1 {
		t.Fatalf("地址列表应 1 条，实际 %d 条：%v", len(list), list)
	}
	assertAppAddressViewKeys(t, "列表", list[0])
	if !reflect.DeepEqual(list[0], created) {
		t.Fatalf("列表与新增地址视图应一致：\n列表=%v\n新增=%v", list[0], created)
	}

	// 结算页默认地址视图：字段集与字段值应与地址列表一致（同源视图）。
	_, skuID := tradeCreateSaleableSPU(t, env, adminToken, "地址视图商品", "1.00", 5)
	tradeAddCart(t, env, token, skuID, 1)
	status, api = env.Request(t, http.MethodGet, "/mall/app/trade/settlement", token, nil)
	mustOK(t, "结算试算", status, api)
	settle := parseJSON(t, string(api.Data))
	settleAddr, ok := settle["address"].(map[string]any)
	if !ok || settleAddr == nil {
		t.Fatalf("结算试算应带默认地址：%s", api.Data)
	}
	assertAppAddressViewKeys(t, "结算", settleAddr)
	if !reflect.DeepEqual(list[0], settleAddr) {
		t.Fatalf("地址列表视图应与结算页地址视图一致：\n列表=%v\n结算=%v", list[0], settleAddr)
	}
}
