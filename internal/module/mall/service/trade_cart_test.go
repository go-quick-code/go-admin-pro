package service_test

import (
	"context"
	"net/http"
	"testing"

	malldto "github.com/go-quick-code/go-admin-pro/internal/module/mall/dto"
	mallservice "github.com/go-quick-code/go-admin-pro/internal/module/mall/service"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/xerr"
)

// trade_cart_test.go 是购物车服务无 io 行为的测试（外部测试包）：缺租户
// 上下文 fail-closed（PR #184 审查 P3），不落 tenant_id=0 脏数据、不进入 repo。
func TestAppAddCartRequiresTenant(t *testing.T) {
	svc := mallservice.New(nil)
	err := svc.AppAddCart(context.Background(), 1, &malldto.AppCartAddReq{SKUID: 1, Count: 1})
	if err == nil {
		t.Fatalf("无租户上下文加购应拒绝")
	}
	e, ok := xerr.As(err)
	if !ok || e.Status != http.StatusUnauthorized {
		t.Fatalf("无租户上下文加购应 401，实际 %v", err)
	}
}
