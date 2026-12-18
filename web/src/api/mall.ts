import request from '@/utils/request'
import { downloadExcel } from '@/utils/download'

// mall 会员域 API（issue #174/#175，docs/mall-mvp-spec.md §4/§5）：管理端
// 会员/等级/地址/积分。商品/交易域与 C 端端点随 T3/T5 追加。
// 积分余额只经后端唯一入账入口变动（ApplyPointChange）：前端只有「调整」
// 触发端（adjustMemberPoint），不存在任何直改余额的接口。
//
// 本模块类型与后端 HTTP 契约对齐（issue #197）：
//   - 请求筛选字段对应 internal/module/mall/dto/*.go 的 form/json tag；
//   - 响应字段对应 internal/module/mall/model/*.go 与 dto 视图的 JSON tag；
//   - 金额字段一律为后端 money.Money 序列化的两位小数十进制字符串；
//   - 分页响应统一为 response.PageResult { list, total }；
//   - 分类树 children 为递归节点（omitempty，叶子节点可能不带该键）。
// 后端 C 端 /mall/app/* 端点无 admin 消费方，本文件不收录 C 端函数
//（router.go RegisterPublic 注释）。

// ---------- 通用类型 ----------

/** 金额（后端 money.Money JSON 契约：十进制字符串，如 "1234.56"）。 */
export type Money = string

/** 分页查询参数（后端 form:"pageNo"/"pageSize"，缺省由后端归一化为 1/10）。 */
export interface PageParams {
  pageNo?: number
  pageSize?: number
}

/** 分页响应（后端 response.PageResult）。 */
export interface ApiPage<T> {
  list: T[]
  total: number
}

/** 实体公共字段（后端 model.BaseEntity；软删/审计操作人不落 JSON）。 */
export interface BaseEntity {
  id: number
  createTime: string
  updateTime: string
}

// request 响应拦截器在 code=0 时已解包 data 并直接返回（非 AxiosResponse）；
// 调用点以 axios 的 (T, T) 泛型把运行时解包契约写入签名，不使用类型断言。

// ---------- Excel 导出（spec §1 第 8 步，PR #184 审查补票） ----------
// 三个管理列表导出返回 xlsx 二进制（responseType: blob，照 pay.ts 先例），
// 复用列表筛选与租户隔离口径；权限码 mall:<entity>:export（后端 403 由
// 拦截器提示）。参数类型与对应列表筛选 DTO 一致（分页参数由 ExcelActions
// 剔除，后端导出不消费）。
export function exportMembers(params?: MemberPageParams): Promise<unknown> {
  return downloadExcel('/mall/member/export-excel', params)
}
export function exportProductSPUs(params?: SPUPageParams): Promise<unknown> {
  return downloadExcel('/mall/product/spu/export-excel', params)
}
export function exportTradeOrders(params?: TradeOrderPageParams): Promise<unknown> {
  return downloadExcel('/mall/trade/order/export-excel', params)
}

// ---------- 会员（mall:member:*） ----------

/** 会员实体（model.MemberUser；passwordHash 不落 JSON）。 */
export interface MemberUser extends BaseEntity {
  tenantId: number
  mobile: string
  nickname: string
  avatarUrl: string
  /** 0 启用 / 1 停用（与 system/pay 一致）。 */
  status: number
  levelId: number
  pointBalance: number
  remark: string
}

/** 会员收货地址（model.MemberAddress；管理端随会员详情返回，含归属字段）。 */
export interface MemberAddress extends BaseEntity {
  tenantId: number
  userId: number
  receiverName: string
  receiverMobile: string
  province: string
  city: string
  district: string
  detail: string
  /** 0 否 / 1 是。 */
  isDefault: number
}

/** 会员详情（dto.MemberDetail：会员主行 + 收货地址清单）。 */
export interface MemberDetail extends MemberUser {
  addresses: MemberAddress[]
}

/** 会员分页筛选（dto.MemberPageReq）。 */
export interface MemberPageParams extends PageParams {
  mobile?: string
  nickname?: string
  levelId?: number
  status?: number
}

/** 创建会员请求（dto.MemberSaveReq；password 空 = 不设密码）。 */
export interface MemberSaveParams {
  mobile: string
  password?: string
  nickname?: string
  avatarUrl?: string
  levelId?: number
  status?: number
  remark?: string
}

/** 修改会员请求（dto.MemberUpdateReq；id 在 body）。 */
export interface MemberUpdateParams extends MemberSaveParams {
  id: number
}

// mobile 租户内唯一（后端撞键 409）；password 选填（空 = 不设/不改密码，
// 服务端 bcrypt 散列）；会员无删除端点（停启用覆盖生命周期，spec §4）。
export function pageMembers(params: MemberPageParams): Promise<ApiPage<MemberUser>> {
  return request.get<ApiPage<MemberUser>, ApiPage<MemberUser>>('/mall/member/page', { params })
}
export function getMember(id: number): Promise<MemberDetail> {
  return request.get<MemberDetail, MemberDetail>(`/mall/member/${id}`)
}
export function createMember(data: MemberSaveParams): Promise<MemberUser> {
  return request.post<MemberUser, MemberUser>('/mall/member', data)
}
export function updateMember(data: MemberUpdateParams): Promise<boolean> {
  return request.put<boolean, boolean>('/mall/member', data)
}
// 停启用（PUT /mall/member/:id/status）：status 0 启用 / 1 停用。
export function updateMemberStatus(id: number, status: number): Promise<boolean> {
  return request.put<boolean, boolean>(`/mall/member/${id}/status`, { status })
}

// ---------- 积分（issue #175） ----------

/** 积分流水（model.MemberPointRecord；append-only）。 */
export interface MemberPointRecord extends BaseEntity {
  tenantId: number
  userId: number
  /** order_pay / order_cancel / admin_adjust。 */
  bizType: string
  bizId: number
  point: number
  balanceAfter: number
  remark: string
}

/** 积分配置（model.MemberPointConfig；租户级单行）。 */
export interface MemberPointConfig extends BaseEntity {
  tenantId: number
  /** 1 元实付 = N 积分（0 = 支付不入账）。 */
  pointPerYuan: number
  remark: string
}

/** 积分调整请求（dto.PointAdjustReq）。 */
export interface PointAdjustParams {
  userId: number
  point: number
  remark?: string
}

/** 积分流水分页筛选（dto.PointRecordPageReq；会员 ID 在路径）。 */
export interface PointRecordPageParams extends PageParams {
  bizType?: string
}

/** 更新积分配置请求（dto.PointConfigSaveReq）。 */
export interface PointConfigSaveParams {
  pointPerYuan: number
  remark?: string
}

// 调整（POST /mall/member/adjust-point，挂 mall:member:update）：point 可正
// 可负，0 拒绝（400）；余额扣成负数 409；返回流水（含 balanceAfter 快照）。
export function adjustMemberPoint(data: PointAdjustParams): Promise<MemberPointRecord> {
  return request.post<MemberPointRecord, MemberPointRecord>('/mall/member/adjust-point', data)
}
// 按会员流水（GET /mall/member/:id/point-records，挂 mall:member:query）：
// 分页，bizType 过滤选填（order_pay/order_cancel/admin_adjust）；id 正序
// （重放序：逐笔 point 累计恒等于 point_balance）。
export function pagePointRecords(
  userId: number,
  params: PointRecordPageParams,
): Promise<ApiPage<MemberPointRecord>> {
  return request.get<ApiPage<MemberPointRecord>, ApiPage<MemberPointRecord>>(`/mall/member/${userId}/point-records`, { params })
}
// 积分配置（GET /mall/point-config，挂 mall:point:query）：租户级单行，
// 行缺失后端按默认 pointPerYuan=1 惰性建行。
export function getPointConfig(): Promise<MemberPointConfig> {
  return request.get<MemberPointConfig, MemberPointConfig>('/mall/point-config')
}
// 更新积分配置（PUT /mall/point-config，挂 mall:point:update）：
// pointPerYuan ≥ 0（0 = 支付不入账）。
export function updatePointConfig(data: PointConfigSaveParams): Promise<MemberPointConfig> {
  return request.put<MemberPointConfig, MemberPointConfig>('/mall/point-config', data)
}

// ---------- 会员等级（mall:level:*） ----------

/** 会员等级（model.MemberLevel；name/level 租户内唯一）。 */
export interface MemberLevel extends BaseEntity {
  tenantId: number
  name: string
  level: number
  experience: number
  status: number
  remark: string
}

/** 等级分页筛选（dto.LevelPageReq）。 */
export interface LevelPageParams extends PageParams {
  name?: string
  status?: number
}

/** 创建等级请求（dto.LevelSaveReq）。 */
export interface LevelSaveParams {
  name: string
  level: number
  experience?: number
  status?: number
  remark?: string
}

/** 修改等级请求（dto.LevelUpdateReq；id 在 body）。 */
export interface LevelUpdateParams extends LevelSaveParams {
  id: number
}

// name/level 租户内唯一（后端撞键 409）；被会员引用禁删（后端 409）。
export function pageLevels(params: LevelPageParams): Promise<ApiPage<MemberLevel>> {
  return request.get<ApiPage<MemberLevel>, ApiPage<MemberLevel>>('/mall/level/page', { params })
}
// 启用等级清单（登录 + mall:member:query）：会员表单等级下拉数据源。
export function listLevelOptions(): Promise<MemberLevel[]> {
  return request.get<MemberLevel[], MemberLevel[]>('/mall/level/list')
}
export function createLevel(data: LevelSaveParams): Promise<MemberLevel> {
  return request.post<MemberLevel, MemberLevel>('/mall/level', data)
}
export function updateLevel(data: LevelUpdateParams): Promise<boolean> {
  return request.put<boolean, boolean>('/mall/level', data)
}
export function deleteLevel(id: number): Promise<boolean> {
  return request.delete<boolean, boolean>(`/mall/level/${id}`)
}

// ---------- 商品分类（mall:category:*，issue #176） ----------

/** 商品分类树节点（model.ProductCategory；两级树，children 为 omitempty）。 */
export interface ProductCategory extends BaseEntity {
  tenantId: number
  /** 0=根分类。 */
  parentId: number
  name: string
  sort: number
  status: number
  children?: ProductCategory[]
}

/** 创建分类请求（dto.CategorySaveReq）。 */
export interface ProductCategorySaveParams {
  parentId?: number
  name: string
  sort?: number
  status?: number
}

/** 修改分类请求（dto.CategoryUpdateReq；id 在 body）。 */
export interface ProductCategoryUpdateParams extends ProductCategorySaveParams {
  id: number
}

// 两级树：parentId 0=根，父必须是根级（后端 400）；同级 name 唯一（后端
// 409）；有子级或被 SPU 引用禁删（后端 409）。
export function treeProductCategories(): Promise<ProductCategory[]> {
  return request.get<ProductCategory[], ProductCategory[]>('/mall/product/category/tree')
}
export function createProductCategory(data: ProductCategorySaveParams): Promise<ProductCategory> {
  return request.post<ProductCategory, ProductCategory>('/mall/product/category', data)
}
export function updateProductCategory(data: ProductCategoryUpdateParams): Promise<boolean> {
  return request.put<boolean, boolean>('/mall/product/category', data)
}
export function deleteProductCategory(id: number): Promise<boolean> {
  return request.delete<boolean, boolean>(`/mall/product/category/${id}`)
}

// ---------- 商品品牌（mall:brand:*，issue #176） ----------

/** 商品品牌（model.ProductBrand；name 租户内唯一）。 */
export interface ProductBrand extends BaseEntity {
  tenantId: number
  name: string
  picUrl: string
  status: number
  remark: string
}

/** 品牌分页筛选（dto.BrandPageReq）。 */
export interface BrandPageParams extends PageParams {
  name?: string
  status?: number
}

/** 创建品牌请求（dto.BrandSaveReq）。 */
export interface BrandSaveParams {
  name: string
  picUrl?: string
  status?: number
  remark?: string
}

/** 修改品牌请求（dto.BrandUpdateReq；id 在 body）。 */
export interface BrandUpdateParams extends BrandSaveParams {
  id: number
}

// name 租户内唯一（后端 409）。
export function pageBrands(params: BrandPageParams): Promise<ApiPage<ProductBrand>> {
  return request.get<ApiPage<ProductBrand>, ApiPage<ProductBrand>>('/mall/product/brand/page', { params })
}
export function createBrand(data: BrandSaveParams): Promise<ProductBrand> {
  return request.post<ProductBrand, ProductBrand>('/mall/product/brand', data)
}
export function updateBrand(data: BrandUpdateParams): Promise<boolean> {
  return request.put<boolean, boolean>('/mall/product/brand', data)
}
export function deleteBrand(id: number): Promise<boolean> {
  return request.delete<boolean, boolean>(`/mall/product/brand/${id}`)
}

// ---------- 商品属性（mall:property:*，issue #176） ----------

/** 商品属性名（model.ProductProperty）。 */
export interface ProductProperty extends BaseEntity {
  tenantId: number
  name: string
}

/** 商品属性值（model.ProductPropertyValue；归属属性名）。 */
export interface ProductPropertyValue extends BaseEntity {
  tenantId: number
  propertyId: number
  name: string
}

/** 属性名分页筛选（dto.PropertyPageReq）。 */
export interface PropertyPageParams extends PageParams {
  name?: string
}

/** 创建属性名请求（dto.PropertySaveReq）。 */
export interface PropertySaveParams {
  name: string
}

/** 修改属性名请求（dto.PropertyUpdateReq；id 在 body）。 */
export interface PropertyUpdateParams extends PropertySaveParams {
  id: number
}

/** 创建属性值请求（dto.PropertyValueSaveReq）。 */
export interface PropertyValueSaveParams {
  propertyId: number
  name: string
}

/** 修改属性值请求（dto.PropertyValueUpdateReq；归属不可改）。 */
export interface PropertyValueUpdateParams {
  id: number
  name: string
}

// 属性名 name 租户内唯一（后端 409）；属性值 (propertyId, name) 唯一（后端
// 409）；删除属性名后端级联删其属性值。
export function pageProperties(params: PropertyPageParams): Promise<ApiPage<ProductProperty>> {
  return request.get<ApiPage<ProductProperty>, ApiPage<ProductProperty>>('/mall/product/property/page', { params })
}
export function createProperty(data: PropertySaveParams): Promise<ProductProperty> {
  return request.post<ProductProperty, ProductProperty>('/mall/product/property', data)
}
export function updateProperty(data: PropertyUpdateParams): Promise<boolean> {
  return request.put<boolean, boolean>('/mall/product/property', data)
}
export function deleteProperty(id: number): Promise<boolean> {
  return request.delete<boolean, boolean>(`/mall/product/property/${id}`)
}
// 属性值：propertyId 归属属性名（body）；修改只可改名（归属不可改）。
export function listPropertyValues(propertyId: number): Promise<ProductPropertyValue[]> {
  return request.get<ProductPropertyValue[], ProductPropertyValue[]>(`/mall/product/property/${propertyId}/value`)
}
export function createPropertyValue(data: PropertyValueSaveParams): Promise<ProductPropertyValue> {
  return request.post<ProductPropertyValue, ProductPropertyValue>('/mall/product/property/value', data)
}
export function updatePropertyValue(data: PropertyValueUpdateParams): Promise<boolean> {
  return request.put<boolean, boolean>('/mall/product/property/value', data)
}
export function deletePropertyValue(id: number): Promise<boolean> {
  return request.delete<boolean, boolean>(`/mall/product/property/value/${id}`)
}

// ---------- 商品 SPU/SKU（mall:spu:*，issue #177） ----------

/** SKU 规格快照元素（服务端按主数据反查写入的 JSON 快照）。 */
export interface SkuPropertySnapshot {
  propertyId: number
  propertyName: string
  valueId: number
  valueName: string
}

/** 商品 SKU（model.ProductSKU；properties 为服务端快照 JSON 数组）。 */
export interface ProductSKU extends BaseEntity {
  tenantId: number
  spuId: number
  properties: SkuPropertySnapshot[]
  price: Money
  marketPrice: Money
  picUrl: string
  stock: number
  /** 0 否 / 1 是（主 SKU，每个 SPU 恰一条）。 */
  first: number
}

/** 商品 SPU（model.ProductSPU；分页项不含 skus，详情含主 SKU 恒首位的 skus）。 */
export interface ProductSPU extends BaseEntity {
  tenantId: number
  categoryId: number
  /** 0=未关联品牌。 */
  brandId: number
  name: string
  picUrl: string
  sliderPicUrls: string[]
  detail: string
  /** 0 单规格 / 1 多规格。 */
  specType: number
  marketPrice: Money
  /** 0 下架 / 1 上架。 */
  status: number
  sort: number
  skus?: ProductSKU[]
}

/** SPU 分页筛选（dto.SPUPageReq）。 */
export interface SPUPageParams extends PageParams {
  name?: string
  categoryId?: number
  brandId?: number
  status?: number
}

/** SKU 规格项引用（dto.SPUSkuPropertyReq；名称由服务端反查写定）。 */
export interface SkuPropertyRef {
  propertyId: number
  valueId: number
}

/** SKU 保存项（dto.SPUSkuReq；id 可选为 issue #191 稳定 SKU ID 增量保存）。 */
export interface SPUSkuSaveParams {
  /** 更新时携带现存 SKU ID 原地更新；创建必须为 0/不传（非零 400）。 */
  id?: number
  properties?: SkuPropertyRef[]
  price: Money
  marketPrice?: Money
  picUrl?: string
  stock: number
  first?: boolean
}

/** 创建 SPU 请求（dto.SPUSaveReq）。 */
export interface SPUSaveParams {
  categoryId: number
  brandId?: number
  name: string
  picUrl?: string
  sliderPicUrls?: string[]
  detail?: string
  specType: number
  marketPrice?: Money
  status?: number
  sort?: number
  skus: SPUSkuSaveParams[]
}

/** 修改 SPU 请求（dto.SPUUpdateReq；id 在 body）。 */
export interface SPUUpdateParams extends SPUSaveParams {
  id: number
}

// name 租户内唯一（后端 409）；分类必须叶子（后端 400）；SKU 规格引用的
// 属性值必须存在且归属对应属性（后端 400）；金额一律十进制字符串（Money
// 口径，不经 float）；SKU 规格名称快照由后端按主数据反查写定（前端只传
// propertyId/valueId）。删除约束：被订单引用禁删（后端 409，T6 生效）。
export function pageProductSPUs(params: SPUPageParams): Promise<ApiPage<ProductSPU>> {
  return request.get<ApiPage<ProductSPU>, ApiPage<ProductSPU>>('/mall/product/spu/page', { params })
}
// 详情含 skus 数组（主 SKU 恒首位，properties 为规格快照 JSON）。
export function getProductSPU(id: number): Promise<ProductSPU> {
  return request.get<ProductSPU, ProductSPU>(`/mall/product/spu/${id}`)
}
export function createProductSPU(data: SPUSaveParams): Promise<ProductSPU> {
  return request.post<ProductSPU, ProductSPU>('/mall/product/spu', data)
}
// 更新为字段全量覆盖 + SKU 集增量/全量替换（携带现存 SKU ID 原地更新，
// 不带的未提交旧 SKU 后端软删；全部不带 ID 走旧式全量替换）。
export function updateProductSPU(data: SPUUpdateParams): Promise<boolean> {
  return request.put<boolean, boolean>('/mall/product/spu', data)
}
// 上下架（PUT /mall/product/spu/:id/status）：status 0 下架 / 1 上架
//（只有上架可被购买，T5 生效）。
export function updateProductSPUStatus(id: number, status: number): Promise<boolean> {
  return request.put<boolean, boolean>(`/mall/product/spu/${id}/status`, { status })
}
export function deleteProductSPU(id: number): Promise<boolean> {
  return request.delete<boolean, boolean>(`/mall/product/spu/${id}`)
}

// ---------- 交易订单（mall:trade:*，issue #180） ----------

/** 管理端订单项成交快照（dto.AdminOrderItemResp）。 */
export interface AdminOrderItem {
  id: number
  spuId: number
  skuId: number
  spuName: string
  skuPicUrl: string
  skuProperties: SkuPropertySnapshot[]
  price: Money
  count: number
  subtotal: Money
}

/** 管理端订单主行公共字段（dto.AdminOrderResp 与 model.TradeOrder 共同契约）。 */
export interface AdminOrderBase {
  id: number
  no: string
  userId: number
  /** 0 待支付 / 10 已支付 / 20 已完成 / 30 已取消 / 40 已关闭。 */
  status: number
  type: number
  userRemark: string
  adminRemark: string
  payOrderId: number
  payOrderNo: string
  payChannelCode: string
  payTime: string | null
  cancelTime: string | null
  cancelReason: string
  closeTime: string | null
  closeReason: string
  totalQuantity: number
  itemMoney: Money
  discountMoney: Money
  postage: Money
  payMoney: Money
  receiverName: string
  receiverMobile: string
  receiverArea: string
  receiverDetail: string
  createTime: string
}

/** 管理端订单分页项（model.TradeOrder 序列化：带租户/更新时间，不含 items）。 */
export interface AdminOrderListItem extends AdminOrderBase {
  tenantId: number
  updateTime: string
}

/** 管理端订单详情（dto.AdminOrderResp：管理面字段全量 + items）。 */
export interface AdminOrderDetail extends AdminOrderBase {
  items: AdminOrderItem[]
}

/** 管理端订单分页筛选（dto.AdminOrderPageReq；时间布局 YYYY-MM-DD [HH:mm:ss]）。 */
export interface TradeOrderPageParams extends PageParams {
  status?: number
  no?: string
  userId?: number
  startTime?: string
  endTime?: string
}

// 管理端订单面：分页（状态/编号模糊/会员 ID/时间过滤）/详情（含订单项成交
// 快照与 payOrderNo 等管理字段全量）/管理员备注（任意状态可补注）/取消
//（仅待支付，后端其余状态 409，库存回补同事务）/完成（仅已支付 10→20，
// 后端走状态机）。金额一律十进制字符串（Money 口径）。
export function pageTradeOrders(params: TradeOrderPageParams): Promise<ApiPage<AdminOrderListItem>> {
  return request.get<ApiPage<AdminOrderListItem>, ApiPage<AdminOrderListItem>>('/mall/trade/order/page', { params })
}
export function getTradeOrder(id: number): Promise<AdminOrderDetail> {
  return request.get<AdminOrderDetail, AdminOrderDetail>(`/mall/trade/order/${id}`)
}
// 管理员备注（PUT /mall/trade/order/:id/remark，挂 mall:trade:update）：
// ≤500 字，终态也允许补注。
export function updateTradeOrderRemark(id: number, remark: string): Promise<boolean> {
  return request.put<boolean, boolean>(`/mall/trade/order/${id}/remark`, { remark })
}
// 取消（POST /mall/trade/order/:id/cancel，挂 mall:trade:cancel）：仅待支付；
// cancel_reason 由后端记「管理员取消」。
export function cancelTradeOrder(id: number): Promise<boolean> {
  return request.post<boolean, boolean>(`/mall/trade/order/${id}/cancel`)
}
// 完成（POST /mall/trade/order/:id/complete，挂 mall:trade:complete）：仅已支付。
export function completeTradeOrder(id: number): Promise<boolean> {
  return request.post<boolean, boolean>(`/mall/trade/order/${id}/complete`)
}
