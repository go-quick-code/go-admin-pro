package service

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	mallmodel "github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/xerr"
)

// point_rules.go 是积分域字段级校验的纯函数（issue #175，
// docs/mall-mvp-spec.md §3.1/§3.4；照 member_rules.go 形状）：
//   - biz_type ∈ 三类枚举（order_pay/order_cancel/admin_adjust）；
//   - 变动积分非零（正入负出，0 无意义一律 400）；
//   - point_per_yuan ∈ [0, MaxPointPerYuan]（0 = 支付不入账，合法配置）。
//
// 余额不足（409）与会员不存在（404）不是纯函数可判——由 service 层在
// 行锁内/存在性查询后翻译。

// ValidatePointBizType 校验积分流水业务类型 ∈ 三类枚举（spec §3.1）。
func ValidatePointBizType(bizType string) error {
	if !mallmodel.IsMemberPointBizType(bizType) {
		return xerr.BadRequest(fmt.Sprintf("积分流水业务类型 %q 不合法：期望 order_pay / order_cancel / admin_adjust", bizType))
	}
	return nil
}

// validatePointRange 校验变动积分落在积分列 int（signed 32-bit）范围内：
// member_user.point_balance / member_point_record.point / balance_after 三列
// 均为 MySQL int，超界值让 MySQL 报 out-of-range（被翻译为 500）或在 Go
// int 加总时回绕成负数误报 409。入口统一拦成 400。
func validatePointRange(point int) error {
	if int64(point) > math.MaxInt32 || int64(point) < math.MinInt32 {
		return xerr.BadRequest(fmt.Sprintf("变动积分 %d 超出范围：期望 [%d, %d] 的整数",
			point, int64(math.MinInt32), int64(math.MaxInt32)))
	}
	return nil
}

// ValidateAdjustPoint 校验变动积分：非零（正入负出，0 拒绝——调整弹窗与
// 入账入口共用同一规则，spec §4「point 可正可负，0 拒绝」），且不超出
// 32 位积分列范围。
func ValidateAdjustPoint(point int) error {
	if point == 0 {
		return xerr.BadRequest("变动积分不能为 0：正数入账、负数扣减")
	}
	return validatePointRange(point)
}

// ValidatePointRemark 校验调整备注：选填，≤500 字（DB varchar(500) 按
// utf8mb4 字符计，rune 口径同 ValidateLevelName）。
func ValidatePointRemark(remark string) error {
	if utf8.RuneCountInString(strings.TrimSpace(remark)) > 500 {
		return xerr.BadRequest("备注不能超过 500 字")
	}
	return nil
}

// MaxPointPerYuan 是 point_per_yuan 的上界（每 1 元实付最多入账 1000 积分）：
// 防异常配置导致积分/余额 int 列溢出与超发（PR #184 审查 P3）；0 仍表示
// 支付不入账（合法配置）。
const MaxPointPerYuan = 1000

// ValidatePointPerYuan 校验积分配置：∈ [0, MaxPointPerYuan]（0 = 支付成功
// 不入账，合法；负数无意义、超上界溢出风险，一律 400，spec §3.1
// 「point_per_yuan int NOT NULL DEFAULT 1」）。
func ValidatePointPerYuan(pointPerYuan int) error {
	if pointPerYuan < 0 || pointPerYuan > MaxPointPerYuan {
		return xerr.BadRequest(fmt.Sprintf("point_per_yuan %d 不合法：应为 0-%d 的整数（0 = 支付不入账）",
			pointPerYuan, MaxPointPerYuan))
	}
	return nil
}
