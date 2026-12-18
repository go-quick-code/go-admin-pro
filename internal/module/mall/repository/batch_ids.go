package repository

// batch_ids.go 是 mall 按 ID 批量查询的共享分块规则（issue #190，规格 §4）：
// 全部 6 个按 ID 批量查询（会员等级/商品分类/品牌/会员/SKU/SPU）统一经
// QueryByIDChunks 按固定块大小 500 切分 IN 列表，避免极端规模超过 MySQL
// 占位符上限。每块查询沿用各自原有谓词（租户插件自动追加 tenant_id、
// gorm 软删过滤），跨块结果直接合并——调用方按 ID 建映射，不依赖返回顺序；
// 空 ID 集合不产生任何数据库查询。

// BatchIDChunkSize 是 mall 按 ID 批量查询（IN 列表）的固定分块大小。
const BatchIDChunkSize = 500

// ChunkIDs 把 ID 列表按固定分块大小 500 切成连续块；空列表返回 nil。
func ChunkIDs(ids []int64) [][]int64 {
	if len(ids) == 0 {
		return nil
	}
	chunks := make([][]int64, 0, (len(ids)+BatchIDChunkSize-1)/BatchIDChunkSize)
	for start := 0; start < len(ids); start += BatchIDChunkSize {
		end := start + BatchIDChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunks = append(chunks, ids[start:end])
	}
	return chunks
}

// QueryByIDChunks 按 ChunkIDs 分块执行 query 并合并各块结果；空 IDs 直接
// 返回 nil 且不调用 query；任一块失败返回 nil 与该错误。
func QueryByIDChunks[T any](ids []int64, query func(chunk []int64) ([]T, error)) ([]T, error) {
	var all []T
	for _, chunk := range ChunkIDs(ids) {
		part, err := query(chunk)
		if err != nil {
			return nil, err
		}
		all = append(all, part...)
	}
	return all, nil
}
