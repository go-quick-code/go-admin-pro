// Package api 是 mall 模块的 HTTP 入口（统一前缀 /mall，issue #174，
// docs/mall-mvp-spec.md §2/§4）。
//
// 管理端全部挂受保护组（RegisterProtected，调用方需已挂载 Auth 中间件）；
// C 端 /mall/app/* 挂公开组（RegisterPublic，无登录，handler 内会员令牌
// 自校验 + IP 限速，issue #178 T5——spec §7 裁决 2：不动 router 三组结构）。
// 权限码前缀 mall:member:* / mall:level:* / mall:point:*（会员域）、
// mall:category:* / mall:brand:* / mall:property:* / mall:spu:*（商品域）、
// mall:trade:*（交易域）（spec §7，ADR 0023 收敛），requirePermission 注入
// 先例对照 pay/crm（svc + requirePermission + location）。
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
	"github.com/go-quick-code/go-admin-pro/internal/module/mall/service"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/ratelimit"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/response"
	"github.com/go-quick-code/go-admin-pro/internal/pkg/web"
)

// PermissionMiddleware 由 system 模块提供权限中间件。
type PermissionMiddleware func(code string) gin.HandlerFunc

// Handler 是 mall 模块的 HTTP 入口。
type Handler struct {
	svc  *service.Service
	perm PermissionMiddleware
	// location 是业务时区（ADR 0006）：导出端点（handler_export.go sendExcel）
	// 消费它生成文件名日期键（response.SendXLSX，按业务时区不依赖服务器 TZ）；
	// 注入签名对照 pay/crm 的 New。
	location *time.Location
	// appAuthLimiter/appBrowseLimiter 是 C 端公开端点（/mall/app/*，issue
	// #178）的 IP 限速器：注册/登录 10 次/分钟（弱凭证暴力尝试面），令牌
	// 端点（我的信息/商品浏览）60 次/分钟（照 system publicIPLimit 先例）。
	// 随 Handler 实例创建（集成测试每用例独立 env 即独立计数）；进程内单
	// 实例语义，多实例部署由反代层另配（照 pay demoNotifyLimiter 同款定位）。
	appAuthLimiter   *ratelimit.Limiter
	appBrowseLimiter *ratelimit.Limiter
}

// New 创建 mall Handler。perm 复用 system 的 RequirePermission。
func New(svc *service.Service, perm PermissionMiddleware, location *time.Location) *Handler {
	if location == nil {
		location = time.Local
	}
	return &Handler{
		svc:              svc,
		perm:             perm,
		location:         location,
		appAuthLimiter:   ratelimit.New(appAuthIPLimit, time.Minute),
		appBrowseLimiter: ratelimit.New(appBrowseIPLimit, time.Minute),
	}
}

func bindJSON(c *gin.Context, v interface{}) bool {
	if err := c.ShouldBindJSON(v); err != nil {
		response.BadRequest(c, "请求参数错误："+err.Error())
		return false
	}
	return true
}

// bindJSONAllowEmpty 与 bindJSON 同形状，但允许空请求体：空体（io.EOF，
// 含零字节/纯空白）视为未提供 JSON 参数、保留 DTO 零值并返回 true；非法
// JSON、字段 binding 校验失败与超过 maxBytes 的请求体仍一律 400。请求体
// 先用 MaxBytesReader 收口（参照 message/system 模块 bindJSONLimit 先例），
// 避免空体容忍路径引入无界读取。用户文案统一中文并说清字段与期望，原始
// 绑定/校验错误只写服务端日志（CODING_STANDARDS「错误与文案」）。
func bindJSONAllowEmpty(c *gin.Context, v interface{}, maxBytes int64) bool {
	if c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	}
	err := c.ShouldBindJSON(v)
	if err == nil || errors.Is(err, io.EOF) {
		return true
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		response.BadRequest(c, fmt.Sprintf("请求体过大，上限 %dKB", maxBytes>>10))
		return false
	}
	slog.Warn("mall 请求参数绑定失败", "path", c.FullPath(), "err", err)
	response.BadRequest(c, bindJSONErrorMessage(v, err))
	return false
}

// bindJSONErrorMessage 把 JSON 绑定/校验错误翻译为不暴露内部细节的中文
// 文案：字段校验错误说明字段与期望，JSON 语法错误/字段类型不符给出通用
// 中文提示。
func bindJSONErrorMessage(v interface{}, err error) string {
	var validationErrs validator.ValidationErrors
	if errors.As(err, &validationErrs) {
		msgs := make([]string, 0, len(validationErrs))
		for _, fieldErr := range validationErrs {
			msgs = append(msgs, describeValidationField(v, fieldErr))
		}
		return "请求参数错误：" + strings.Join(msgs, "；")
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		if typeErr.Field == "" {
			return "请求参数格式错误"
		}
		return fmt.Sprintf("请求参数错误：字段 %s 格式不正确", typeErr.Field)
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "请求体不是合法的 JSON"
	}
	return "请求参数错误"
}

// describeValidationField 按校验标签生成字段级中文文案（字段名取 JSON tag，
// 与请求体键名一致）。
func describeValidationField(v interface{}, fieldErr validator.FieldError) string {
	field := jsonFieldName(v, fieldErr.Field())
	switch fieldErr.Tag() {
	case "required":
		return fmt.Sprintf("字段 %s 不能为空", field)
	case "max":
		return fmt.Sprintf("字段 %s 长度不能超过 %s 字", field, fieldErr.Param())
	case "min":
		return fmt.Sprintf("字段 %s 长度不能少于 %s 字", field, fieldErr.Param())
	default:
		return fmt.Sprintf("字段 %s 不合法", field)
	}
}

// jsonFieldName 把结构体字段名转换为 JSON 字段名（无 json tag 时回落 Go
// 字段名），让校验失败文案与请求体键名一致。
func jsonFieldName(v interface{}, goField string) string {
	t := reflect.TypeOf(v)
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return goField
	}
	field, ok := t.FieldByName(goField)
	if !ok {
		return goField
	}
	tag := strings.Split(field.Tag.Get("json"), ",")[0]
	if tag == "" || tag == "-" {
		return goField
	}
	return tag
}

func bindQuery(c *gin.Context, v interface{}) bool {
	if err := c.ShouldBindQuery(v); err != nil {
		response.BadRequest(c, "查询参数错误："+err.Error())
		return false
	}
	return true
}

func pathID(c *gin.Context) (int64, bool) {
	id, ok := web.ParseID(c, "id")
	if !ok {
		response.BadRequest(c, "非法的 ID")
		return 0, false
	}
	return id, true
}
