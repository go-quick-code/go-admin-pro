package seed_test

import (
	"testing"

	mallmodel "github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	paymodel "github.com/go-quick-code/go-admin-pro/internal/module/pay/model"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/tenant"
	"github.com/go-quick-code/go-admin-pro/internal/seed"
)

// ---------- 会员等级种子：软删/改名/跨租户/固定 ID 冲突（PR #184 审查 P2） ----------

// TestSeedMemberLevelSoftDeleteNotResurrected 管理员软删默认等级后重复 seed：
// 不复活、不撞主键、不报错。
func TestSeedMemberLevelSoftDeleteNotResurrected(t *testing.T) {
	db := newSeedUnitDB(t)
	if err := seed.Run(db, false); err != nil {
		t.Fatalf("首次 seed 失败: %v", err)
	}
	if err := tenant.Skip(db).Where("tenant_id = 1").Delete(&mallmodel.MemberLevel{}).Error; err != nil {
		t.Fatalf("软删默认会员等级: %v", err)
	}

	if err := seed.Run(db, false); err != nil {
		t.Fatalf("软删后重复 seed 不应报错: %v", err)
	}

	var scoped, unscoped int64
	if err := tenant.Skip(db).Model(&mallmodel.MemberLevel{}).Where("tenant_id = 1").Count(&scoped).Error; err != nil {
		t.Fatalf("统计在册等级: %v", err)
	}
	if err := tenant.Skip(db).Unscoped().Model(&mallmodel.MemberLevel{}).Where("tenant_id = 1").Count(&unscoped).Error; err != nil {
		t.Fatalf("统计含软删等级: %v", err)
	}
	if scoped != 0 || unscoped != 1 {
		t.Fatalf("软删等级不应复活：在册 %d / 含软删 %d，期望 0 / 1", scoped, unscoped)
	}
}

// TestSeedMemberLevelRenamePreserved 管理员改名默认等级后重复 seed：不覆盖
// 名称、不新增行、不报错。
func TestSeedMemberLevelRenamePreserved(t *testing.T) {
	db := newSeedUnitDB(t)
	if err := seed.Run(db, false); err != nil {
		t.Fatalf("首次 seed 失败: %v", err)
	}
	if err := tenant.Skip(db).Model(&mallmodel.MemberLevel{}).
		Where("tenant_id = 1").Update("name", "管理员改名等级").Error; err != nil {
		t.Fatalf("改名默认等级: %v", err)
	}

	if err := seed.Run(db, false); err != nil {
		t.Fatalf("改名后重复 seed 不应报错: %v", err)
	}

	var rows []mallmodel.MemberLevel
	if err := tenant.Skip(db).Unscoped().Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("读取等级: %v", err)
	}
	if len(rows) != 1 || rows[0].Name != "管理员改名等级" || rows[0].TenantID != 1 {
		t.Fatalf("改名等级不应被种子覆盖或复制：%+v", rows)
	}
}

// TestSeedMemberLevelOtherTenantDoesNotBlockDefault 别租户已有等级行（且占用了
// 自增 ID 1）时，默认租户 1 的「普通会员」种子仍须写入成功（不阻止、不撞 PK）。
func TestSeedMemberLevelOtherTenantDoesNotBlockDefault(t *testing.T) {
	db := newSeedUnitDB(t)
	other := &mallmodel.MemberLevel{
		TenantID: 2, Name: "租户二等级", Level: 1, Experience: 0, Status: mallmodel.StatusEnable,
	}
	if err := tenant.Skip(db).Create(other).Error; err != nil {
		t.Fatalf("预置别租户等级: %v", err)
	}

	if err := seed.Run(db, false); err != nil {
		t.Fatalf("别租户数据不应阻止默认租户种子: %v", err)
	}

	var level mallmodel.MemberLevel
	if err := tenant.Skip(db).
		Where("tenant_id = 1 AND name = ?", "普通会员").
		First(&level).Error; err != nil {
		t.Fatalf("默认租户普通会员种子应存在: %v", err)
	}
	if level.Level != 1 || level.Experience != 0 || level.Status != mallmodel.StatusEnable {
		t.Fatalf("默认租户普通会员种子字段不符：%+v", level)
	}
	var total int64
	if err := tenant.Skip(db).Unscoped().Model(&mallmodel.MemberLevel{}).Count(&total).Error; err != nil {
		t.Fatalf("统计等级总数: %v", err)
	}
	if total != 2 {
		t.Fatalf("等级总数应为 2（别租户 + 默认租户），实际 %d", total)
	}
}

// ---------- mall 支付应用种子：软删/改名/跨租户/事务/幂等（PR #184 审查 P2） ----------

// TestSeedMallPayAppSoftDeleteNotResurrected 管理员删除默认 mall 应用（先解绑
// 再软删应用）后重复 seed：不复活应用/绑定、不撞固定 ID 主键、不报错。
func TestSeedMallPayAppSoftDeleteNotResurrected(t *testing.T) {
	db := newSeedUnitDB(t)
	if err := seed.Run(db, false); err != nil {
		t.Fatalf("首次 seed 失败: %v", err)
	}
	if err := tenant.Skip(db).Where("app_id = ?", 5011).Delete(&paymodel.AppChannel{}).Error; err != nil {
		t.Fatalf("软删 mall 应用绑定: %v", err)
	}
	if err := tenant.Skip(db).Where("id = ?", 5011).Delete(&paymodel.App{}).Error; err != nil {
		t.Fatalf("软删 mall 应用: %v", err)
	}

	if err := seed.Run(db, false); err != nil {
		t.Fatalf("软删后重复 seed 不应报错: %v", err)
	}

	var appLive, appAll, bindingLive, bindingAll int64
	if err := tenant.Skip(db).Model(&paymodel.App{}).Where("tenant_id = 1 AND app_key = ?", "mall").Count(&appLive).Error; err != nil {
		t.Fatalf("统计在册 mall 应用: %v", err)
	}
	if err := tenant.Skip(db).Unscoped().Model(&paymodel.App{}).Where("tenant_id = 1").Count(&appAll).Error; err != nil {
		t.Fatalf("统计含软删 mall 应用: %v", err)
	}
	if err := tenant.Skip(db).Model(&paymodel.AppChannel{}).Where("tenant_id = 1").Count(&bindingLive).Error; err != nil {
		t.Fatalf("统计在册 mall 绑定: %v", err)
	}
	if err := tenant.Skip(db).Unscoped().Model(&paymodel.AppChannel{}).Where("tenant_id = 1").Count(&bindingAll).Error; err != nil {
		t.Fatalf("统计含软删 mall 绑定: %v", err)
	}
	if appLive != 0 || appAll != 1 || bindingLive != 0 || bindingAll != 1 {
		t.Fatalf("软删 mall 应用/绑定不应复活：app 在册 %d/含软删 %d，binding 在册 %d/含软删 %d",
			appLive, appAll, bindingLive, bindingAll)
	}
}

// TestSeedMallPayAppRenamePreserved 管理员改名 mall 应用（app_key 变更）后重复
// seed：不覆盖改名、不因固定 ID 5011 撞主键报错、不新增应用。
func TestSeedMallPayAppRenamePreserved(t *testing.T) {
	db := newSeedUnitDB(t)
	if err := seed.Run(db, false); err != nil {
		t.Fatalf("首次 seed 失败: %v", err)
	}
	if err := tenant.Skip(db).Model(&paymodel.App{}).
		Where("tenant_id = 1 AND id = 5011").
		Updates(map[string]any{"app_key": "mall-custom", "name": "管理员改名应用"}).Error; err != nil {
		t.Fatalf("改名 mall 应用: %v", err)
	}

	if err := seed.Run(db, false); err != nil {
		t.Fatalf("改名后重复 seed 不应报错: %v", err)
	}

	var rows []paymodel.App
	if err := tenant.Skip(db).Unscoped().Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("读取应用: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != 5011 || rows[0].AppKey != "mall-custom" || rows[0].Name != "管理员改名应用" {
		t.Fatalf("改名 mall 应用不应被覆盖或复制：%+v", rows)
	}
}

// TestSeedMallPayAppOtherTenantDoesNotBlockDefault 别租户已有 app_key=mall
// 的应用时，默认租户 1 的 mall 应用种子（5011 + mock 绑定 5012）仍须写入。
func TestSeedMallPayAppOtherTenantDoesNotBlockDefault(t *testing.T) {
	db := newSeedUnitDB(t)
	other := &paymodel.App{
		TenantID: 2, AppKey: "mall", Name: "租户二商城应用", Status: paymodel.StatusEnable,
	}
	if err := tenant.Skip(db).Create(other).Error; err != nil {
		t.Fatalf("预置别租户 mall 应用: %v", err)
	}

	if err := seed.Run(db, false); err != nil {
		t.Fatalf("别租户数据不应阻止默认租户种子: %v", err)
	}

	var app paymodel.App
	if err := tenant.Skip(db).Where("tenant_id = 1 AND id = ?", 5011).First(&app).Error; err != nil {
		t.Fatalf("默认租户 mall 应用 5011 应存在: %v", err)
	}
	if app.AppKey != "mall" || app.Status != paymodel.StatusEnable {
		t.Fatalf("默认租户 mall 应用字段不符：%+v", app)
	}
	var binding paymodel.AppChannel
	if err := tenant.Skip(db).Where("tenant_id = 1 AND app_id = ? AND channel_code = ?", 5011, "mock").
		First(&binding).Error; err != nil {
		t.Fatalf("默认租户 mall 应用 mock 绑定应存在: %v", err)
	}
	if binding.ID != 5012 {
		t.Fatalf("mock 绑定应使用固定 ID 5012，实际 %d", binding.ID)
	}
	var total int64
	if err := tenant.Skip(db).Unscoped().Model(&paymodel.App{}).Count(&total).Error; err != nil {
		t.Fatalf("统计应用总数: %v", err)
	}
	if total != 2 {
		t.Fatalf("应用总数应为 2（别租户 + 默认租户），实际 %d", total)
	}
}

// TestSeedMallPayAppTransactional 应用与渠道绑定同一事务：绑定写入失败时
// 应用写入必须整体回滚，不留无 bindings 的 app。
func TestSeedMallPayAppTransactional(t *testing.T) {
	db := newSeedUnitDB(t)
	// 预占绑定固定 ID 5012（别租户行），让 seed 的 binding 插入必撞主键。
	occupied := &paymodel.AppChannel{
		BaseEntity:  paymodel.BaseEntity{ID: 5012},
		TenantID:    2,
		AppID:       999,
		ChannelCode: "mock",
	}
	if err := tenant.Skip(db).Create(occupied).Error; err != nil {
		t.Fatalf("预占绑定 ID 5012: %v", err)
	}

	if err := seed.Run(db, false); err == nil {
		t.Fatalf("绑定固定 ID 撞主键时 seed 应返回错误")
	}

	var leftover int64
	if err := tenant.Skip(db).Unscoped().Model(&paymodel.App{}).
		Where("tenant_id = 1 AND id = ?", 5011).Count(&leftover).Error; err != nil {
		t.Fatalf("统计回滚后的应用: %v", err)
	}
	if leftover != 0 {
		t.Fatalf("绑定失败时应用创建应随事务回滚，实际残留 %d 行", leftover)
	}
}

// TestSeedMallBaseRepeatIdempotent 重复 seed：会员等级与 mall 应用/绑定计数
// 不变，字段保持。
func TestSeedMallBaseRepeatIdempotent(t *testing.T) {
	db := newSeedUnitDB(t)
	if err := seed.Run(db, false); err != nil {
		t.Fatalf("首次 seed 失败: %v", err)
	}
	if err := seed.Run(db, false); err != nil {
		t.Fatalf("重复 seed 失败: %v", err)
	}
	assertCount(t, db, &mallmodel.MemberLevel{}, 1, "会员等级（重复 seed）")
	assertCount(t, db, &paymodel.App{}, 1, "支付应用（重复 seed）")
	assertCount(t, db, &paymodel.AppChannel{}, 1, "应用渠道绑定（重复 seed）")
	assertMemberLevelSeed(t, db)
	var app paymodel.App
	if err := tenant.Skip(db).First(&app, 5011).Error; err != nil {
		t.Fatalf("读取 mall 应用: %v", err)
	}
	if app.TenantID != 1 || app.AppKey != "mall" {
		t.Fatalf("mall 应用种子字段不符：%+v", app)
	}
	var binding paymodel.AppChannel
	if err := tenant.Skip(db).First(&binding, 5012).Error; err != nil {
		t.Fatalf("读取 mall 绑定: %v", err)
	}
	if binding.TenantID != 1 || binding.AppID != 5011 || binding.ChannelCode != "mock" {
		t.Fatalf("mall 绑定种子字段不符：%+v", binding)
	}
}
