package importer

// DuplicateStrategy 决定导入时如何处理已存在的 URL。
type DuplicateStrategy int

const (
	// Skip 跳过已存在的 URL（同一批内重复也只保留第一条）。
	Skip DuplicateStrategy = iota
	// Overwrite 保留新条目并计入 overwritten，由调用方覆盖旧记录。
	Overwrite
	// KeepBoth 全部保留，不做去重。
	KeepBoth
)

// Merge 依据已有 URL 集合 existing 决定 items 中哪些条目需要写入。
//
// 返回的 keep 为待写入条目（保持原顺序），skipped 为按 Skip 跳过的条数，
// overwritten 为按 Overwrite 命中的条数；KeepBoth 下两者恒为 0。同一批次内的
// 重复 URL 也按相同策略处理：已决定保留的 URL 会立即加入判重集合，因此
// Skip 下后出现的重复项同样被跳过。
//
// URL 按原样精确比较（应使用已归一化的 URL；本包解析时已去除首尾空白）。
// 未知策略按 KeepBoth 处理，避免误删用户数据。
func Merge(existing map[string]struct{}, items []Item, strategy DuplicateStrategy) (keep []Item, skipped, overwritten int) {
	switch strategy {
	case Skip, Overwrite, KeepBoth:
	default:
		strategy = KeepBoth
	}

	seen := make(map[string]struct{}, len(existing)+len(items))
	for u := range existing {
		seen[u] = struct{}{}
	}

	for _, it := range items {
		_, dup := seen[it.URL]
		switch strategy {
		case Skip:
			if dup {
				skipped++
				continue
			}
		case Overwrite:
			if dup {
				overwritten++
			}
		}
		keep = append(keep, it)
		seen[it.URL] = struct{}{}
	}
	return keep, skipped, overwritten
}
