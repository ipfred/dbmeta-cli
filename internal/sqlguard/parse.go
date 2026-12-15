// Package sqlguard validates read-only SQL queries using a MySQL AST parser
// and evaluates EXPLAIN execution plans against strict safety policies.
package sqlguard

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/dolthub/vitess/go/vt/sqlparser"

	"dbmeta-cli/internal/guard"
)

// ErrRejected means the query or its execution plan violated safety rules (exit code 8).
var ErrRejected = errors.New("查询被安全策略拒绝")

// TableRef identifies a database.table referenced by a query.
type TableRef struct {
	Database string `json:"database"`
	Table    string `json:"table"`
}

// ParsedQuery holds the normalized SQL and metadata extracted from its AST.
type ParsedQuery struct {
	SQL             string
	Databases       []string
	Tables          []TableRef
	HasLimit        bool
	Limit           int
	Offset          int64
	IsPureAggregate bool
}

var systemSchemas = map[string]bool{
	"information_schema": true,
	"mysql":              true,
	"performance_schema": true,
	"sys":                true,
	"__tencentdb__":      true,
	"__cdb_recycle_bin__": true,
}

var forbiddenFuncs = map[string]bool{
	"sleep":                     true,
	"benchmark":                 true,
	"get_lock":                  true,
	"release_lock":              true,
	"release_all_locks":         true,
	"is_free_lock":              true,
	"is_used_lock":              true,
	"load_file":                 true,
	"wait_for_executed_gtid_set": true,
	"master_pos_wait":           true,
	"source_pos_wait":           true,
}

// Parse parses rawSQL with a MySQL AST parser and enforces read-only, single-statement,
// non-locking, non-system-schema, and safe-function constraints.
func Parse(rawSQL, defaultDB string) (*ParsedQuery, error) {
	trimmed := strings.TrimSpace(rawSQL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: SQL 不能为空", ErrRejected)
	}
	if defaultDB != "" {
		if err := guard.Ident("库名", defaultDB); err != nil {
			return nil, err
		}
		if systemSchemas[strings.ToLower(defaultDB)] {
			return nil, fmt.Errorf("%w: 禁止查询系统库 %q", ErrRejected, defaultDB)
		}
	}

	pieces, err := sqlparser.SplitStatementToPieces(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: SQL 语法解析失败: %v", ErrRejected, err)
	}
	var nonEmpty []string
	for _, p := range pieces {
		if s := strings.TrimSpace(p); s != "" {
			nonEmpty = append(nonEmpty, s)
		}
	}
	if len(nonEmpty) == 0 {
		return nil, fmt.Errorf("%w: SQL 不能为空", ErrRejected)
	}
	if len(nonEmpty) > 1 {
		return nil, fmt.Errorf("%w: 仅允许单条 SQL 语句(检测到 %d 条)", ErrRejected, len(nonEmpty))
	}

	cleanSQL := nonEmpty[0]
	stmt, err := sqlparser.Parse(cleanSQL)
	if err != nil {
		return nil, fmt.Errorf("%w: SQL 语法解析失败: %v", ErrRejected, err)
	}

	topSel, ok := stmt.(sqlparser.SelectStatement)
	if !ok {
		return nil, fmt.Errorf("%w: 仅允许 SELECT 查询语句(不支持 %T)", ErrRejected, stmt)
	}

	cteNames := map[string]bool{}
	dbSet := map[string]bool{}
	tableSet := map[TableRef]bool{}

	walkErr := sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		if node == nil {
			return true, nil
		}
		if rv := reflect.ValueOf(node); rv.Kind() == reflect.Ptr && rv.IsNil() {
			return true, nil
		}
		switch n := node.(type) {
		case *sqlparser.With:
			if n.Recursive {
				return false, fmt.Errorf("%w: 禁止使用 WITH RECURSIVE 递归查询", ErrRejected)
			}
			for _, cte := range n.Ctes {
				if name := strings.ToLower(cte.As.String()); name != "" {
					cteNames[name] = true
				}
			}
		case *sqlparser.Select:
			if n.Lock != nil && strings.TrimSpace(n.Lock.Type) != "" {
				return false, fmt.Errorf("%w: 禁止加锁读取(%s)", ErrRejected, strings.TrimSpace(n.Lock.Type))
			}
			if n.Into != nil {
				return false, fmt.Errorf("%w: 禁止 SELECT ... INTO 导出或写变量", ErrRejected)
			}
		case *sqlparser.SetOp:
			if n.Lock != nil && strings.TrimSpace(n.Lock.Type) != "" {
				return false, fmt.Errorf("%w: 禁止加锁读取(%s)", ErrRejected, strings.TrimSpace(n.Lock.Type))
			}
			if n.Into != nil {
				return false, fmt.Errorf("%w: 禁止 SELECT ... INTO 导出或写变量", ErrRejected)
			}
		case *sqlparser.ParenSelect:
			if n.Lock != nil && strings.TrimSpace(n.Lock.Type) != "" {
				return false, fmt.Errorf("%w: 禁止加锁读取(%s)", ErrRejected, strings.TrimSpace(n.Lock.Type))
			}
			if n.GetInto() != nil {
				return false, fmt.Errorf("%w: 禁止 SELECT ... INTO 导出或写变量", ErrRejected)
			}
		case *sqlparser.AssignmentExpr, *sqlparser.SetVarExpr:
			return false, fmt.Errorf("%w: 禁止在查询中使用变量赋值", ErrRejected)
		case *sqlparser.FuncExpr:
			fn := strings.ToLower(n.Name.String())
			if forbiddenFuncs[fn] {
				return false, fmt.Errorf("%w: 禁止调用函数 %s()", ErrRejected, fn)
			}
		case *sqlparser.AliasedTableExpr:
			tn, ok := n.Expr.(sqlparser.TableName)
			if !ok || tn.IsEmpty() {
				return true, nil
			}
			if !tn.SchemaQualifier.IsEmpty() {
				return false, fmt.Errorf("%w: 不支持三段式表名 %s", ErrRejected, sqlparser.String(tn))
			}
			db := tn.DbQualifier.String()
			tbl := tn.Name.String()
			if db == "" && strings.EqualFold(tbl, "dual") {
				return true, nil
			}
			if db == "" && cteNames[strings.ToLower(tbl)] {
				return true, nil
			}
			if db == "" {
				if defaultDB == "" {
					return false, fmt.Errorf("%w: 表 %q 未指定库名,请写成 库.表 或通过 -d <库> 指定默认库", ErrRejected, tbl)
				}
				db = defaultDB
			}
			if err := guard.Ident("库名", db); err != nil {
				return false, fmt.Errorf("%w: %v", ErrRejected, err)
			}
			if err := guard.Ident("表名", tbl); err != nil {
				return false, fmt.Errorf("%w: %v", ErrRejected, err)
			}
			if systemSchemas[strings.ToLower(db)] {
				return false, fmt.Errorf("%w: 禁止查询系统库 %q", ErrRejected, db)
			}
			dbSet[db] = true
			tableSet[TableRef{Database: db, Table: tbl}] = true
		}
		return true, nil
	}, topSel)
	if walkErr != nil {
		return nil, walkErr
	}

	dbs := make([]string, 0, len(dbSet))
	for db := range dbSet {
		dbs = append(dbs, db)
	}
	sort.Strings(dbs)

	tables := make([]TableRef, 0, len(tableSet))
	for t := range tableSet {
		tables = append(tables, t)
	}
	sort.Slice(tables, func(i, j int) bool {
		if tables[i].Database != tables[j].Database {
			return tables[i].Database < tables[j].Database
		}
		return tables[i].Table < tables[j].Table
	})

	pq := &ParsedQuery{
		SQL:             cleanSQL,
		Databases:       dbs,
		Tables:          tables,
		IsPureAggregate: isPureAggregate(topSel),
	}

	if lim := extractTopLimit(topSel); lim != nil {
		rowCount, err := parseNonNegInt(lim.Rowcount)
		if err != nil {
			return nil, fmt.Errorf("%w: LIMIT 必须是正整数常量(%v)", ErrRejected, err)
		}
		if rowCount <= 0 {
			return nil, fmt.Errorf("%w: LIMIT 必须 >= 1", ErrRejected)
		}
		if rowCount > int64(int(^uint(0)>>1)) {
			return nil, fmt.Errorf("%w: LIMIT 数值过大", ErrRejected)
		}
		pq.HasLimit = true
		pq.Limit = int(rowCount)
		if lim.Offset != nil {
			offset, err := parseNonNegInt(lim.Offset)
			if err != nil {
				return nil, fmt.Errorf("%w: OFFSET 必须是非负整数常量(%v)", ErrRejected, err)
			}
			pq.Offset = offset
		}
	}

	return pq, nil
}

// CheckLimits enforces explicit LIMIT requirements, maxLimit cap, and offset bounds.
func CheckLimits(q *ParsedQuery, maxLimit int, maxScanRows int64) error {
	if !q.IsPureAggregate {
		if !q.HasLimit {
			return fmt.Errorf("%w: 非聚合查询必须显式指定 LIMIT(例如 LIMIT 20,上限 %d)", ErrRejected, maxLimit)
		}
		if q.Limit < 1 || q.Limit > maxLimit {
			return fmt.Errorf("%w: LIMIT %d 超出允许范围(1..%d)", ErrRejected, q.Limit, maxLimit)
		}
		if q.Offset < 0 || q.Offset+int64(q.Limit) > maxScanRows {
			return fmt.Errorf("%w: OFFSET(%d) + LIMIT(%d) 超过最大扫描行数限制(%d)", ErrRejected, q.Offset, q.Limit, maxScanRows)
		}
		return nil
	}
	if q.HasLimit && (q.Limit < 1 || q.Limit > maxLimit) {
		return fmt.Errorf("%w: LIMIT %d 超出允许范围(1..%d)", ErrRejected, q.Limit, maxLimit)
	}
	return nil
}

func extractTopLimit(stmt sqlparser.SelectStatement) *sqlparser.Limit {
	switch s := stmt.(type) {
	case *sqlparser.Select:
		return s.Limit
	case *sqlparser.SetOp:
		return s.Limit
	case *sqlparser.ParenSelect:
		return s.Limit
	default:
		return nil
	}
}

func parseNonNegInt(expr sqlparser.Expr) (int64, error) {
	v, ok := expr.(*sqlparser.SQLVal)
	if !ok || v.Type != sqlparser.IntVal {
		return 0, errors.New("仅支持整型字面量")
	}
	n, err := strconv.ParseInt(string(v.Val), 10, 64)
	if err != nil || n < 0 {
		return 0, errors.New("无效的非负整数")
	}
	return n, nil
}

// isPureAggregate returns true only for a single-row aggregate SELECT without
// GROUP BY, HAVING, window functions, or unaggregated column references.
func isPureAggregate(stmt sqlparser.SelectStatement) bool {
	if p, ok := stmt.(*sqlparser.ParenSelect); ok && p.Limit == nil && len(p.OrderBy) == 0 {
		stmt = p.Select
	}
	sel, ok := stmt.(*sqlparser.Select)
	if !ok || len(sel.GroupBy) > 0 || sel.Having != nil || len(sel.Window) > 0 {
		return false
	}
	hasAgg := false
	for _, se := range sel.SelectExprs {
		ae, ok := se.(*sqlparser.AliasedExpr)
		if !ok {
			return false // Reject *, t.*, etc.
		}
		agg, bad := inspectSelectExpr(ae.Expr, false)
		if bad {
			return false
		}
		if agg {
			hasAgg = true
		}
	}
	return hasAgg
}

func inspectSelectExpr(expr sqlparser.Expr, insideAgg bool) (hasAgg bool, hasBad bool) {
	if expr == nil {
		return false, false
	}
	switch e := expr.(type) {
	case *sqlparser.FuncExpr:
		if e.Over != nil {
			return false, true // Window functions produce per-row output
		}
		if e.IsAggregate() {
			for _, arg := range e.Exprs {
				if ae, ok := arg.(*sqlparser.AliasedExpr); ok {
					if _, bad := inspectSelectExpr(ae.Expr, true); bad {
						return false, true
					}
				}
			}
			return true, false
		}
	case *sqlparser.GroupConcatExpr:
		for _, arg := range e.Exprs {
			if ae, ok := arg.(*sqlparser.AliasedExpr); ok {
				if _, bad := inspectSelectExpr(ae.Expr, true); bad {
					return false, true
				}
			}
		}
		return true, false
	case *sqlparser.ColName, *sqlparser.Subquery:
		if !insideAgg {
			return false, true
		}
		return false, false
	}

	var foundAgg, foundBad bool
	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		if node == expr {
			return true, nil
		}
		switch sub := node.(type) {
		case *sqlparser.FuncExpr:
			agg, bad := inspectSelectExpr(sub, insideAgg)
			if bad {
				foundBad = true
				return false, errors.New("stop")
			}
			if agg {
				foundAgg = true
			}
			return false, nil
		case *sqlparser.GroupConcatExpr:
			agg, bad := inspectSelectExpr(sub, insideAgg)
			if bad {
				foundBad = true
				return false, errors.New("stop")
			}
			if agg {
				foundAgg = true
			}
			return false, nil
		case *sqlparser.ColName, *sqlparser.StarExpr, *sqlparser.Subquery:
			if !insideAgg {
				foundBad = true
				return false, errors.New("stop")
			}
			return false, nil
		}
		return true, nil
	}, expr)
	return foundAgg, foundBad
}
