package sqlguard

import (
	"fmt"
	"math"
	"strings"
)

// ExplainRow represents one step of an EXPLAIN plan (MySQL / MariaDB / TiDB).
type ExplainRow struct {
	ID           string `json:"id,omitempty"`
	SelectType   string `json:"select_type,omitempty"`
	Table        string `json:"table,omitempty"`
	Partitions   string `json:"partitions,omitempty"`
	Type         string `json:"type,omitempty"`
	PossibleKeys string `json:"possible_keys,omitempty"`
	Key          string `json:"key,omitempty"`
	KeyLen       string `json:"key_len,omitempty"`
	Ref          string `json:"ref,omitempty"`
	Rows         *int64 `json:"rows"`
	Filtered     string `json:"filtered,omitempty"`
	Extra        string `json:"extra,omitempty"`
}

// ExplainVerdict is the strict policy judgment for an EXPLAIN plan.
type ExplainVerdict struct {
	Passed        bool         `json:"passed"`
	EstimatedRows int64        `json:"estimated_rows"`
	MaxScanRows   int64        `json:"max_scan_rows"`
	Reasons       []string     `json:"reasons,omitempty"`
	Plan          []ExplainRow `json:"plan"`
}

var allowedAccessTypes = map[string]bool{
	"system":          true,
	"const":           true,
	"eq_ref":          true,
	"ref":             true,
	"fulltext":        true,
	"ref_or_null":     true,
	"index_merge":     true,
	"unique_subquery": true,
	"index_subquery":  true,
	"range":           true,
}

var indexRequiredTypes = map[string]bool{
	"eq_ref":          true,
	"ref":             true,
	"fulltext":        true,
	"ref_or_null":     true,
	"index_merge":     true,
	"unique_subquery": true,
	"index_subquery":  true,
	"range":           true,
}

var shortCircuitMarkers = []string{
	"impossible where",
	"no matching row in const table",
	"select tables optimized away",
	"no tables used",
	"zero limit",
	"impossible having",
}

// EvaluateExplain enforces strict index-only access (forbidding ALL and index)
// and caps both per-step and join-block estimated scan rows at maxScanRows.
func EvaluateExplain(plan []ExplainRow, maxScanRows int64) ExplainVerdict {
	v := ExplainVerdict{
		MaxScanRows: maxScanRows,
		Plan:        plan,
	}
	if len(plan) == 0 {
		v.Reasons = append(v.Reasons, "EXPLAIN 未返回任何执行计划步骤")
		return v
	}

	var blockOrder []string
	blocks := map[string]int64{}

	for i, row := range plan {
		stepLabel := fmt.Sprintf("步骤 #%d", i+1)
		if row.ID != "" {
			stepLabel = fmt.Sprintf("步骤 id=%s", row.ID)
		}
		if row.Table != "" {
			stepLabel += fmt.Sprintf(" 表 %s", row.Table)
		}

		// UNION RESULT merges already-checked UNION branches in an internal temp table.
		if strings.EqualFold(strings.TrimSpace(row.SelectType), "UNION RESULT") {
			continue
		}

		if isShortCircuit(row) {
			continue
		}

		typ := strings.ToLower(strings.TrimSpace(row.Type))
		switch typ {
		case "all":
			v.Reasons = append(v.Reasons, fmt.Sprintf("%s: 禁止全表扫描(type=ALL)", stepLabel))
		case "index":
			v.Reasons = append(v.Reasons, fmt.Sprintf("%s: 禁止全索引扫描(type=index)", stepLabel))
		case "":
			v.Reasons = append(v.Reasons, fmt.Sprintf("%s: 执行计划缺少访问类型(type 为空)", stepLabel))
		default:
			if !allowedAccessTypes[typ] {
				v.Reasons = append(v.Reasons, fmt.Sprintf("%s: 不允许的访问类型(type=%s)", stepLabel, row.Type))
			}
		}

		if indexRequiredTypes[typ] && strings.TrimSpace(row.Key) == "" {
			v.Reasons = append(v.Reasons, fmt.Sprintf("%s: 访问类型 %s 未命中索引(key 为空)", stepLabel, row.Type))
		}

		if row.Rows == nil {
			v.Reasons = append(v.Reasons, fmt.Sprintf("%s: 预估扫描行数未知(rows 为 NULL)", stepLabel))
			continue
		}
		rows := *row.Rows
		if rows < 0 {
			rows = 0
		}
		if rows > maxScanRows {
			v.Reasons = append(v.Reasons, fmt.Sprintf("%s: 预估扫描行数 %d 超过上限 %d", stepLabel, rows, maxScanRows))
		}

		blockKey := row.ID
		if blockKey == "" {
			blockKey = fmt.Sprintf("_step_%d", i)
		}
		factor := rows
		if factor < 1 {
			factor = 1
		}
		if cur, exists := blocks[blockKey]; !exists {
			blockOrder = append(blockOrder, blockKey)
			blocks[blockKey] = rows
		} else {
			base := cur
			if base < 1 {
				base = 1
			}
			blocks[blockKey] = satMul(base, factor, maxScanRows+1)
		}
	}

	var total int64
	for _, k := range blockOrder {
		total = satAdd(total, blocks[k], maxScanRows+1)
	}
	v.EstimatedRows = total
	if total > maxScanRows {
		v.Reasons = append(v.Reasons, fmt.Sprintf("总预估扫描行数(%d)超过上限 %d", total, maxScanRows))
	}
	v.Passed = len(v.Reasons) == 0
	return v
}

func isShortCircuit(row ExplainRow) bool {
	if strings.TrimSpace(row.Type) != "" {
		return false
	}
	extra := strings.ToLower(row.Extra)
	for _, m := range shortCircuitMarkers {
		if strings.Contains(extra, m) {
			return true
		}
	}
	return false
}

func satMul(a, b, capVal int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > capVal || b > capVal {
		return capVal
	}
	if a > math.MaxInt64/b {
		return capVal
	}
	p := a * b
	if p > capVal {
		return capVal
	}
	return p
}

func satAdd(a, b, capVal int64) int64 {
	if a >= capVal || b >= capVal {
		return capVal
	}
	if a > math.MaxInt64-b {
		return capVal
	}
	s := a + b
	if s > capVal {
		return capVal
	}
	return s
}
