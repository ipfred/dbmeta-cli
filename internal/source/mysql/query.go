package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	gomysql "github.com/go-sql-driver/mysql"

	"dbmeta-cli/internal/config"
	"dbmeta-cli/internal/guard"
	"dbmeta-cli/internal/source"
	"dbmeta-cli/internal/sqlguard"
)

const (
	sqlTableType      = `SELECT TABLE_TYPE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`
	sqlPrimaryKeyCols = `SELECT COLUMN_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND INDEX_NAME = 'PRIMARY' ORDER BY SEQ_IN_INDEX`
)

type mysqlQuerySource struct {
	conn *sql.Conn
	db   *sql.DB
	warn func(string, ...any)
}

// OpenQuery dials an instance for controlled read-only data querying.
// It enforces inst.AllowQuery, MultiStatements=false, READ ONLY session,
// and tight query execution timeouts.
func OpenQuery(ctx context.Context, inst *config.Instance, defaultDB string, opts Options) (source.QuerySource, error) {
	if !inst.AllowQuery {
		return nil, fmt.Errorf("%w: 实例未开启 allow_query,请用户手动编辑 .dbmeta/config.json 设置 \"allow_query\": true", guard.ErrNotAllowed)
	}
	if defaultDB != "" {
		if err := guard.Ident("库名", defaultDB); err != nil {
			return nil, err
		}
		if err := guard.Database(inst.AllowDatabases, defaultDB); err != nil {
			return nil, err
		}
	}
	timeout, err := inst.EffectiveQueryTimeout()
	if err != nil {
		return nil, err
	}

	cfg := gomysql.NewConfig()
	cfg.User = inst.User
	cfg.Passwd = inst.Password
	cfg.Net = "tcp"
	cfg.Addr = inst.Addr()
	cfg.DBName = defaultDB
	cfg.TLSConfig = inst.EffectiveTLS()
	cfg.Timeout = connectTimeout
	cfg.ReadTimeout = timeout + 5*time.Second
	cfg.WriteTimeout = ioTimeout
	cfg.AllowNativePasswords = true
	cfg.MultiStatements = false

	connector, err := gomysql.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", source.ErrConn, err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return fromQueryDB(ctx, db, timeout, opts)
}

func fromQueryDB(ctx context.Context, db *sql.DB, timeout time.Duration, opts Options) (source.QuerySource, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, classify(err)
	}
	s := &mysqlQuerySource{conn: conn, db: db, warn: opts.Warn}
	if s.warn == nil {
		s.warn = func(string, ...any) {}
	}
	if _, err := conn.ExecContext(ctx, sqlReadOnly); err != nil {
		s.warn("无法将会话设为只读(%v);请确认使用的是只读账号", err)
	}
	ms := timeout.Milliseconds()
	if ms <= 0 {
		ms = 1
	}
	maxExecSQL := fmt.Sprintf("SET SESSION max_execution_time = %d", ms)
	if _, err := conn.ExecContext(ctx, maxExecSQL); err != nil {
		secs := int(math.Ceil(timeout.Seconds()))
		if secs < 1 {
			secs = 1
		}
		maxStmtSQL := fmt.Sprintf("SET SESSION max_statement_time = %d", secs)
		if _, err2 := conn.ExecContext(ctx, maxStmtSQL); err2 != nil {
			s.warn("无法设置语句超时,依赖连接读写超时 %s", timeout)
		}
	}
	return s, nil
}

func (s *mysqlQuerySource) Close() error {
	err := s.conn.Close()
	if e := s.db.Close(); err == nil {
		err = e
	}
	return err
}

func (s *mysqlQuerySource) Explain(ctx context.Context, sqlText string) ([]sqlguard.ExplainRow, error) {
	rows, err := s.conn.QueryContext(ctx, "EXPLAIN "+sqlText)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, classify(err)
	}
	colIdx := make(map[string]int, len(cols))
	for i, c := range cols {
		colIdx[strings.ToLower(strings.TrimSpace(c))] = i
	}
	_, isTiDB := colIdx["estrows"]
	if isTiDB {
		_, isTiDB = colIdx["operator info"]
	}

	var out []sqlguard.ExplainRow
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}

	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, classify(err)
		}
		get := func(name string) (string, bool) {
			idx, ok := colIdx[name]
			if !ok || !vals[idx].Valid {
				return "", false
			}
			return vals[idx].String, true
		}

		if isTiDB {
			out = append(out, mapTiDBExplainRow(get))
			continue
		}

		var er sqlguard.ExplainRow
		er.ID, _ = get("id")
		er.SelectType, _ = get("select_type")
		er.Table, _ = get("table")
		er.Partitions, _ = get("partitions")
		er.Type, _ = get("type")
		er.PossibleKeys, _ = get("possible_keys")
		er.Key, _ = get("key")
		er.KeyLen, _ = get("key_len")
		er.Ref, _ = get("ref")
		er.Filtered, _ = get("filtered")
		er.Extra, _ = get("extra")
		if rs, ok := get("rows"); ok && strings.TrimSpace(rs) != "" {
			if n, err := strconv.ParseInt(strings.TrimSpace(rs), 10, 64); err == nil {
				er.Rows = &n
			}
		}
		out = append(out, er)
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	return out, nil
}

func mapTiDBExplainRow(get func(string) (string, bool)) sqlguard.ExplainRow {
	id, _ := get("id")
	task, _ := get("task")
	accessObj, _ := get("access object")
	opInfo, _ := get("operator info")
	estStr, hasEst := get("estrows")

	var er sqlguard.ExplainRow
	er.ID = "1"
	er.SelectType = task
	er.Extra = strings.TrimSpace(id + " " + opInfo)
	if hasEst {
		if f, err := strconv.ParseFloat(strings.TrimSpace(estStr), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			n := int64(math.Ceil(f))
			er.Rows = &n
		}
	}

	// Extract table/index from TiDB "access object", e.g. "table:t_order, index:idx_uid(user_id)"
	for _, part := range strings.Split(accessObj, ",") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(part, "table:"); ok {
			er.Table = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(part, "index:"); ok {
			if name, _, hasParen := strings.Cut(v, "("); hasParen {
				er.Key = strings.TrimSpace(name)
			} else {
				er.Key = strings.TrimSpace(v)
			}
		}
	}

	op := strings.ToLower(id)
	switch {
	case strings.Contains(op, "tablefullscan"):
		er.Type = "ALL"
	case strings.Contains(op, "indexfullscan"):
		er.Type = "index"
	case strings.Contains(op, "point_get"):
		er.Type = "const"
		if er.Key == "" {
			er.Key = "PRIMARY"
		}
	case strings.Contains(op, "tablerangescan"):
		er.Type = "range"
		if er.Key == "" {
			er.Key = "PRIMARY"
		}
	case strings.Contains(op, "indexrangescan"):
		er.Type = "range"
		if er.Key == "" {
			er.Key = "index"
		}
	default:
		// Non-scan pipeline operators (TableReader, Projection, Limit, Selection, etc.)
		// do not perform an independent table scan; child scan nodes are checked above.
		er.Type = "system"
	}
	return er
}

func (s *mysqlQuerySource) ExecuteQuery(ctx context.Context, sqlText string, maxRows, maxCellLen int) (*source.QueryResult, error) {
	if maxRows <= 0 {
		maxRows = config.DefaultMaxLimit
	}
	rows, err := s.conn.QueryContext(ctx, sqlText)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	rawCols, err := rows.Columns()
	if err != nil {
		return nil, classify(err)
	}
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, classify(err)
	}

	cols := dedupColumns(rawCols)
	res := &source.QueryResult{
		Columns: cols,
		Rows:    []map[string]any{},
	}

	rawVals := make([]sql.RawBytes, len(cols))
	ptrs := make([]any, len(cols))
	for i := range rawVals {
		ptrs[i] = &rawVals[i]
	}

	for rows.Next() {
		if len(res.Rows) >= maxRows {
			res.TruncatedRows = true
			break
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, classify(err)
		}
		rowMap := make(map[string]any, len(cols))
		for i, col := range cols {
			dbType := ""
			if i < len(colTypes) && colTypes[i] != nil {
				dbType = strings.ToUpper(colTypes[i].DatabaseTypeName())
			}
			val, truncated := formatCell(rawVals[i], dbType, maxCellLen)
			if truncated {
				res.TruncatedCells++
			}
			rowMap[col] = val
		}
		res.Rows = append(res.Rows, rowMap)
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	res.RowCount = len(res.Rows)
	return res, nil
}

func (s *mysqlQuerySource) SampleTable(ctx context.Context, db, table string, opts source.SampleOptions) (*source.SampleResult, error) {
	if err := guard.Ident("库名", db); err != nil {
		return nil, err
	}
	if err := guard.Ident("表名", table); err != nil {
		return nil, err
	}
	for _, c := range opts.Columns {
		if err := guard.Ident("列名", c); err != nil {
			return nil, err
		}
	}
	if opts.Limit <= 0 {
		opts.Limit = config.DefaultSampleLimit
	}

	var tableType string
	err := s.conn.QueryRowContext(ctx, sqlTableType, db, table).Scan(&tableType)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s.%s", source.ErrNotFound, db, table)
	}
	if err != nil {
		return nil, classify(err)
	}
	if strings.EqualFold(strings.TrimSpace(tableType), "VIEW") {
		return nil, fmt.Errorf("%w: %s.%s 是视图(VIEW),无法保证不扫描底层大表,请改用 dbmeta-cli query 提交带索引条件和 LIMIT 的 SQL", sqlguard.ErrRejected, db, table)
	}

	pkCols, err := s.primaryKeyColumns(ctx, db, table)
	if err != nil {
		return nil, err
	}

	selectClause := "*"
	if len(opts.Columns) > 0 {
		quoted := make([]string, len(opts.Columns))
		for i, c := range opts.Columns {
			quoted[i] = "`" + c + "`"
		}
		selectClause = strings.Join(quoted, ", ")
	}

	orderMode := "default"
	var sqlText string
	if len(pkCols) == 1 && guard.Ident("主键列", pkCols[0]) == nil {
		orderMode = fmt.Sprintf("pk_desc(%s)", pkCols[0])
		sqlText = fmt.Sprintf("SELECT %s FROM `%s`.`%s` ORDER BY `%s` DESC LIMIT %d",
			selectClause, db, table, pkCols[0], opts.Limit)
	} else {
		sqlText = fmt.Sprintf("SELECT %s FROM `%s`.`%s` LIMIT %d",
			selectClause, db, table, opts.Limit)
	}

	qr, err := s.ExecuteQuery(ctx, sqlText, opts.Limit, opts.MaxCellLen)
	if err != nil {
		return nil, err
	}
	return &source.SampleResult{
		QueryResult: *qr,
		OrderMode:   orderMode,
	}, nil
}

func (s *mysqlQuerySource) primaryKeyColumns(ctx context.Context, db, table string) ([]string, error) {
	rows, err := s.conn.QueryContext(ctx, sqlPrimaryKeyCols, db, table)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, classify(err)
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	return cols, nil
}

func dedupColumns(cols []string) []string {
	out := make([]string, len(cols))
	counts := make(map[string]int, len(cols))
	for i, c := range cols {
		counts[c]++
		if counts[c] == 1 {
			out[i] = c
			continue
		}
		candidate := fmt.Sprintf("%s_%d", c, counts[c])
		for counts[candidate] > 0 {
			counts[c]++
			candidate = fmt.Sprintf("%s_%d", c, counts[c])
		}
		counts[candidate] = 1
		out[i] = candidate
	}
	return out
}

func formatCell(raw sql.RawBytes, dbType string, maxCellLen int) (any, bool) {
	if raw == nil {
		return nil, false
	}
	switch {
	case isBinaryType(dbType):
		return fmt.Sprintf("<BINARY %d bytes>", len(raw)), false
	case isIntType(dbType):
		s := string(raw)
		if strings.Contains(dbType, "UNSIGNED") {
			if u, err := strconv.ParseUint(s, 10, 64); err == nil {
				return u, false
			}
		} else {
			if v, err := strconv.ParseInt(s, 10, 64); err == nil {
				return v, false
			}
		}
		return s, false
	case dbType == "FLOAT" || dbType == "DOUBLE":
		s := string(raw)
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, false
		}
		return s, false
	}

	s := string(raw)
	if maxCellLen > 0 {
		total := utf8.RuneCountInString(s)
		if total > maxCellLen {
			return truncateRunes(s, maxCellLen) + fmt.Sprintf("…(共%d字符)", total), true
		}
	}
	return s, false
}

func isBinaryType(dbType string) bool {
	switch dbType {
	case "BINARY", "VARBINARY", "BLOB", "TINYBLOB", "MEDIUMBLOB", "LONGBLOB", "GEOMETRY", "BIT":
		return true
	default:
		return false
	}
}

func isIntType(dbType string) bool {
	base := strings.TrimSpace(strings.TrimPrefix(strings.ReplaceAll(dbType, "UNSIGNED", ""), "SIGNED"))
	switch base {
	case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "INTEGER", "BIGINT":
		return true
	default:
		return false
	}
}

func truncateRunes(s string, maxRunes int) string {
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}
