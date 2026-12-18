package seed_test

import (
	"testing"

	bpmmodel "github.com/go-quick-code/go-admin-pro/internal/module/bpm/model"
	crmmodel "github.com/go-quick-code/go-admin-pro/internal/module/crm/model"
	inframodel "github.com/go-quick-code/go-admin-pro/internal/module/infra/model"
	infraservice "github.com/go-quick-code/go-admin-pro/internal/module/infra/service"
	mallmodel "github.com/go-quick-code/go-admin-pro/internal/module/mall/model"
	mallservice "github.com/go-quick-code/go-admin-pro/internal/module/mall/service"
	msgmodel "github.com/go-quick-code/go-admin-pro/internal/module/message/model"
	oamodel "github.com/go-quick-code/go-admin-pro/internal/module/oa/model"
	paymodel "github.com/go-quick-code/go-admin-pro/internal/module/pay/model"
	sysmodel "github.com/go-quick-code/go-admin-pro/internal/module/system/model"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/database"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/tenant"
	"github.com/go-quick-code/go-admin-pro/internal/seed"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// newSeedUnitDB 建 sqlite 内存库并迁移 seed.Run(false) 触达的全部表
// （与 seed_test.go TestSeedRunUnderFailClosedTenantPlugin 同款底座），
// 供种子幂等/升级场景单测复用。
func newSeedUnitDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("打开 sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("取 sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	if err := db.AutoMigrate(
		&sysmodel.Tenant{}, &sysmodel.Menu{}, &sysmodel.Dept{}, &sysmodel.Role{},
		&sysmodel.RoleMenu{}, &sysmodel.Post{}, &sysmodel.User{}, &sysmodel.UserRole{},
		&sysmodel.UserPost{}, &sysmodel.DictType{}, &sysmodel.DictData{},
		&sysmodel.TenantPackage{},
		&inframodel.Config{}, &inframodel.Job{},
		&msgmodel.Channel{}, &msgmodel.Template{}, &sysmodel.Area{},
		&paymodel.Channel{},
		&paymodel.App{}, &paymodel.AppChannel{},
		&mallmodel.MemberLevel{},
		&crmmodel.PoolConfig{},
		&bpmmodel.ProcessDefinition{},
		&oamodel.AttendanceShift{}, &oamodel.AttendanceGroup{},
	); err != nil {
		t.Fatalf("建表: %v", err)
	}
	if err := db.Use(database.NewTenantPlugin(database.TenantTables)); err != nil {
		t.Fatalf("安装租户插件: %v", err)
	}
	return db
}

// TestSeedJobsBackfillsMissingJobsOnExistingDB 存量库升级场景（Spec §1 第 7 条）：
// 旧版本已有 7 条定时任务行（管理员改过名称/状态），升级后 seed.Run 必须按
// handler_name 幂等补种新增的 mallOrderTimeoutClose 规格，同时不动既有行。
func TestSeedJobsBackfillsMissingJobsOnExistingDB(t *testing.T) {
	db := newSeedUnitDB(t)
	if err := seed.Run(db, false); err != nil {
		t.Fatalf("首次 seed 失败: %v", err)
	}

	// 模拟存量库：只剩旧 7 条规格——物理删掉本 PR 新增的商城超时关单行，
	// 并模拟管理员改过既有行（改名 + 把演示任务改成启用态）。
	if err := tenant.Skip(db).Unscoped().
		Where("tenant_id = 1 AND handler_name = ?", mallservice.OrderTimeoutCloseJobHandlerName).
		Delete(&inframodel.Job{}).Error; err != nil {
		t.Fatalf("删除 mall 超时关单任务模拟存量库: %v", err)
	}
	if err := tenant.Skip(db).Model(&inframodel.Job{}).
		Where("tenant_id = 1 AND handler_name = ?", infraservice.DemoJobHandlerName).
		Updates(map[string]any{
			"name":   "管理员改名的演示任务",
			"status": inframodel.JobStatusRunning,
		}).Error; err != nil {
		t.Fatalf("修改既有任务模拟管理员变更: %v", err)
	}

	if err := seed.Run(db, false); err != nil {
		t.Fatalf("存量库升级 seed 失败: %v", err)
	}

	var mallJob inframodel.Job
	if err := tenant.Skip(db).
		Where("tenant_id = 1 AND handler_name = ?", mallservice.OrderTimeoutCloseJobHandlerName).
		First(&mallJob).Error; err != nil {
		t.Fatalf("升级后应补种商城订单超时关闭任务: %v", err)
	}
	if mallJob.Name != "商城订单超时关闭" ||
		mallJob.CronExpression != "0 */5 * * * *" ||
		mallJob.Status != inframodel.JobStatusRunning {
		t.Fatalf("补种的商城超时关单任务字段不符：%+v", mallJob)
	}

	var demoJob inframodel.Job
	if err := tenant.Skip(db).
		Where("tenant_id = 1 AND handler_name = ?", infraservice.DemoJobHandlerName).
		First(&demoJob).Error; err != nil {
		t.Fatalf("读取既有任务: %v", err)
	}
	if demoJob.Name != "管理员改名的演示任务" || demoJob.Status != inframodel.JobStatusRunning {
		t.Fatalf("既有任务不应被升级覆盖：%+v", demoJob)
	}

	assertCount(t, db, &inframodel.Job{}, int64(len(seed.JobSpecs)), "定时任务（升级补种后）")
}

// TestSeedJobsDoesNotResurrectSoftDeletedJob 管理员软删某任务后重复 seed：
// Unscoped 仍可见该行，既不复活（重新插入）也不撞唯一/主键报错。
func TestSeedJobsDoesNotResurrectSoftDeletedJob(t *testing.T) {
	db := newSeedUnitDB(t)
	if err := seed.Run(db, false); err != nil {
		t.Fatalf("首次 seed 失败: %v", err)
	}
	if err := tenant.Skip(db).
		Where("tenant_id = 1 AND handler_name = ?", infraservice.DemoJobHandlerName).
		Delete(&inframodel.Job{}).Error; err != nil {
		t.Fatalf("软删演示任务: %v", err)
	}

	if err := seed.Run(db, false); err != nil {
		t.Fatalf("软删后重复 seed 不应报错: %v", err)
	}

	var scoped, unscoped int64
	if err := tenant.Skip(db).Model(&inframodel.Job{}).
		Where("tenant_id = 1 AND handler_name = ?", infraservice.DemoJobHandlerName).
		Count(&scoped).Error; err != nil {
		t.Fatalf("统计在册演示任务: %v", err)
	}
	if err := tenant.Skip(db).Unscoped().Model(&inframodel.Job{}).
		Where("tenant_id = 1 AND handler_name = ?", infraservice.DemoJobHandlerName).
		Count(&unscoped).Error; err != nil {
		t.Fatalf("统计含软删演示任务: %v", err)
	}
	if scoped != 0 || unscoped != 1 {
		t.Fatalf("软删任务不应复活：在册 %d / 含软删 %d，期望 0 / 1", scoped, unscoped)
	}
	assertCount(t, db, &inframodel.Job{}, int64(len(seed.JobSpecs))-1, "定时任务（软删后）")
}

// TestSeedJobsRepeatIsIdempotentWithStatuses 重复 seed：行数不变，状态仍与
// 规格投影一致（issue #63 零值补丁回归网）。
func TestSeedJobsRepeatIsIdempotentWithStatuses(t *testing.T) {
	db := newSeedUnitDB(t)
	if err := seed.Run(db, false); err != nil {
		t.Fatalf("首次 seed 失败: %v", err)
	}
	if err := seed.Run(db, false); err != nil {
		t.Fatalf("重复 seed 失败: %v", err)
	}
	assertCount(t, db, &inframodel.Job{}, int64(len(seed.JobSpecs)), "定时任务（重复 seed）")
	assertSeededJobStatuses(t, db)
}
