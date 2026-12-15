package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"dbmeta-cli/internal/config"
	"dbmeta-cli/internal/guard"
	"dbmeta-cli/internal/routes"
	"dbmeta-cli/internal/source"
	"dbmeta-cli/internal/sqlguard"
)

const queryUsage = `用法: dbmeta-cli query "<SQL>" [选项]
       dbmeta-cli query -f <文件|-> [选项]

在显式开启 allow_query 的实例上执行受控只读 SQL。查询结果不落盘缓存。

安全门禁(硬拦截,无 --force):
  1. AST 校验: 仅允许单条 SELECT/UNION/CTE;禁止 DML/DDL、加锁(FOR UPDATE)、导出(INTO)、
     递归 CTE、危险函数(SLEEP/LOAD_FILE 等)和系统库;非纯单行聚合必须显式写 LIMIT。
  2. EXPLAIN 门禁: 执行前必须先跑 EXPLAIN,严格禁止全表扫描(ALL)和全索引扫描(index),
     且预估扫描行数 <= max_scan_rows(默认 10000)。

选项:
  -i, --instance <实例>  指定实例(多实例均有该库时必须指定)
  -d, --db <库>          默认库名(SQL 中表名未带库前缀时使用)
  -f, --file <文件|->    从文件或标准输入(-)读取 SQL
  --explain              仅输出 EXPLAIN 计划与门禁判定结果,不执行查询
  --format json|md|tsv   输出格式,默认 json
  --max-cell-len <N>     单字段最大字符数(超长截断),默认 200
  -o <文件>              写到指定文件而不是 stdout
  --dir <目录>           ` + dirFlagHelp

func queryCommand() *Command {
	return &Command{
		Name:  "query",
		Short: "执行受控只读 SQL(AST + EXPLAIN 严格门禁)",
		Usage: queryUsage,
		Run:   runQuery,
	}
}

func runQuery(ctx context.Context, env *Env, args []string) error {
	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	dir := dirFlag(fs)
	var instFlag string
	fs.StringVar(&instFlag, "instance", "", "")
	fs.StringVar(&instFlag, "i", "", "")
	var dbFlag string
	fs.StringVar(&dbFlag, "db", "", "")
	fs.StringVar(&dbFlag, "d", "", "")
	var fileFlag string
	fs.StringVar(&fileFlag, "file", "", "")
	fs.StringVar(&fileFlag, "f", "", "")
	explainOnly := fs.Bool("explain", false, "")
	format := fs.String("format", "json", "")
	maxCellLen := fs.Int("max-cell-len", config.DefaultMaxCellLen, "")
	outFile := fs.String("o", "", "")

	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if err := validateOutputFlags(*format, *maxCellLen); err != nil {
		return err
	}
	if instFlag != "" {
		if err := guard.InstanceName(instFlag); err != nil {
			return err
		}
	}
	if dbFlag != "" {
		if err := guard.Ident("库名", dbFlag); err != nil {
			return err
		}
	}

	rawSQL, err := readSQLInput(env, pos, fileFlag)
	if err != nil {
		return err
	}

	p, err := loadProject(env, *dir)
	if err != nil {
		return err
	}

	parsed, err := sqlguard.Parse(rawSQL, dbFlag)
	if err != nil {
		return err
	}

	instName, inst, err := resolveQueryInstance(ctx, env, p, parsed.Databases, instFlag)
	if err != nil {
		return err
	}

	if err := sqlguard.CheckLimits(parsed, inst.EffectiveMaxLimit(), inst.EffectiveMaxScanRows()); err != nil {
		return err
	}
	if err := requireCredentials(p, instName, inst); err != nil {
		return err
	}
	qTimeout, err := inst.EffectiveQueryTimeout()
	if err != nil {
		return usageErr("%v", err)
	}

	ctx, cancel := context.WithTimeout(ctx, qTimeout+10*time.Second)
	defer cancel()

	src, err := env.OpenQuery(ctx, inst, dbFlag, env.warn)
	if err != nil {
		return err
	}
	defer src.Close()

	plan, err := src.Explain(ctx, parsed.SQL)
	if err != nil {
		return err
	}
	verdict := sqlguard.EvaluateExplain(plan, inst.EffectiveMaxScanRows())

	if *explainOnly {
		body, err := formatExplainOutput(instName, verdict, *format)
		if err != nil {
			return err
		}
		if err := writeOutputBytes(env, body, *outFile); err != nil {
			return err
		}
		if !verdict.Passed {
			return fmt.Errorf("%w: %s", sqlguard.ErrRejected, strings.Join(verdict.Reasons, "; "))
		}
		return nil
	}

	if !verdict.Passed {
		planText, _ := formatExplainTableMD(verdict.Plan)
		if planText != "" {
			fmt.Fprintf(env.Stderr, "dbmeta: EXPLAIN 执行计划(%s):\n%s\n", instName, planText)
		}
		return fmt.Errorf("%w: %s", sqlguard.ErrRejected, strings.Join(verdict.Reasons, "; "))
	}

	start := env.Now()
	res, err := src.ExecuteQuery(ctx, parsed.SQL, inst.EffectiveMaxLimit(), *maxCellLen)
	if err != nil {
		return err
	}
	elapsed := env.Now().Sub(start)
	env.logf("instance=%s, est_scan=%d, returned=%d, elapsed=%s, truncated_cells=%d",
		instName, verdict.EstimatedRows, res.RowCount, elapsed.Round(time.Millisecond), res.TruncatedCells)
	if res.TruncatedRows {
		env.logf("警告: 结果超过上限 %d 行,已截断", inst.EffectiveMaxLimit())
	}

	body, err := formatQueryOutput(instName, "", res, &verdict, *format)
	if err != nil {
		return err
	}
	return writeOutputBytes(env, body, *outFile)
}

func readSQLInput(env *Env, pos []string, fileFlag string) (string, error) {
	switch {
	case fileFlag != "" && len(pos) > 0:
		return "", usageErr("位置参数 SQL 和 -f 不能同时使用")
	case fileFlag == "" && len(pos) == 0:
		return "", usageErr("需要提供 SQL 语句或使用 -f <文件|->\n\n%s", queryUsage)
	case fileFlag == "" && len(pos) > 1:
		return "", usageErr("只接受一条 SQL 字符串参数(请用引号包裹整条 SQL)")
	case fileFlag == "-":
		if env.Stdin == nil {
			return "", usageErr("标准输入不可用")
		}
		b, err := io.ReadAll(io.LimitReader(env.Stdin, 1<<20))
		if err != nil {
			return "", err
		}
		return string(b), nil
	case fileFlag != "":
		b, err := os.ReadFile(fileFlag)
		if err != nil {
			return "", usageErr("读取 SQL 文件失败: %v", err)
		}
		return string(b), nil
	default:
		return pos[0], nil
	}
}

func validateOutputFlags(format string, maxCellLen int) error {
	switch format {
	case "json", "md", "tsv":
	default:
		return usageErr("--format 只能是 json、md 或 tsv")
	}
	if maxCellLen < 0 {
		return usageErr("--max-cell-len 不能为负数")
	}
	return nil
}

// resolveQueryInstance selects the single target instance for data queries.
// Unlike table get (which fans out to all instances), data queries require
// allow_query=true and an unambiguous single instance.
func resolveQueryInstance(ctx context.Context, env *Env, p *project, dbs []string, pinned string) (string, *config.Instance, error) {
	if pinned != "" {
		inst, err := p.cfg.Instance(pinned)
		if err != nil {
			return "", nil, usageErr("%v", err)
		}
		if !inst.AllowQuery {
			return "", nil, fmt.Errorf("%w: 实例 %q 未开启数据查询(allow_query=false),请用户手动编辑 %s 添加 \"allow_query\": true",
				guard.ErrNotAllowed, pinned, displayPath(env, config.ConfigPath(p.dir)))
		}
		for _, db := range dbs {
			if err := guard.Database(inst.AllowDatabases, db); err != nil {
				return "", nil, err
			}
		}
		return pinned, inst, nil
	}

	if len(dbs) == 0 {
		return "", nil, usageErr("该 SQL 未涉及具体库表,请通过 -i <实例> 指定目标实例")
	}

	rt, err := routes.Load(p.dir)
	if err != nil {
		return "", nil, &CodedError{Code: ExitUsage, Err: err}
	}

	findMatches := func() []string {
		counts := map[string]int{}
		for _, db := range dbs {
			for _, n := range rt.Lookup(db, func(n string) bool {
				i, ok := p.cfg.Instances[n]
				return ok && guard.Database(i.AllowDatabases, db) == nil
			}) {
				counts[n]++
			}
		}
		var out []string
		for n, c := range counts {
			if c == len(dbs) {
				out = append(out, n)
			}
		}
		sort.Strings(out)
		return out
	}

	matches := findMatches()
	if len(matches) == 0 {
		if names := autoSyncTargets(p, rt, env.Now()); len(names) > 0 {
			env.logf("routes.json 里没有找到同时包含库 %s 的实例,先同步实例的库名: %s", strings.Join(dbs, ", "), strings.Join(names, ", "))
			res := syncInstances(ctx, env, p, names)
			applySync(rt, res, env.Now())
			for _, r := range res {
				if r.err != nil {
					env.logf("警告: 实例 %s 同步失败: %v", r.name, r.err)
				}
			}
			if err := saveRoutes(p, rt); err != nil {
				env.logf("警告: %v", err)
			}
			matches = findMatches()
		}
	}

	if len(matches) == 0 {
		return "", nil, usageErr("库 %s 没有出现在任何实例里(或没有单个实例同时包含这些库)。可用 dbmeta-cli db list 查看映射,或用 -i <实例> 直接指定", strings.Join(dbs, ", "))
	}

	var enabled, disabled []string
	for _, n := range matches {
		if p.cfg.Instances[n].AllowQuery {
			enabled = append(enabled, n)
		} else {
			disabled = append(disabled, n)
		}
	}

	switch len(enabled) {
	case 0:
		return "", nil, fmt.Errorf("%w: 包含库 %s 的实例(%s)均未开启 allow_query,请用户手动编辑 %s 为目标实例添加 \"allow_query\": true",
			guard.ErrNotAllowed, strings.Join(dbs, ", "), strings.Join(disabled, ", "), displayPath(env, config.ConfigPath(p.dir)))
	case 1:
		name := enabled[0]
		env.logf("routed to instance %s", name)
		return name, p.cfg.Instances[name], nil
	default:
		labels := make([]string, len(enabled))
		for i, n := range enabled {
			inst := p.cfg.Instances[n]
			if inst.Env != "" {
				labels[i] = fmt.Sprintf("%s(%s)", n, inst.Env)
			} else {
				labels[i] = n
			}
		}
		return "", nil, usageErr("库 %s 在多个已开启 allow_query 的实例中存在: %s,请通过 -i <实例> 指定",
			strings.Join(dbs, ", "), strings.Join(labels, ", "))
	}
}

type queryOutputPayload struct {
	Instance       string                   `json:"instance"`
	OrderMode      string                   `json:"order_mode,omitempty"`
	EstimatedScan  *int64                   `json:"estimated_scan,omitempty"`
	Columns        []string                 `json:"columns"`
	Rows           []map[string]any         `json:"rows"`
	RowCount       int                      `json:"row_count"`
	TruncatedCells int                      `json:"truncated_cells"`
	TruncatedRows  bool                     `json:"truncated_rows,omitempty"`
	Explain        *sqlguard.ExplainVerdict `json:"-"`
}

func formatQueryOutput(instName, orderMode string, res *source.QueryResult, verdict *sqlguard.ExplainVerdict, format string) ([]byte, error) {
	switch format {
	case "json":
		p := queryOutputPayload{
			Instance:       instName,
			OrderMode:      orderMode,
			Columns:        res.Columns,
			Rows:           res.Rows,
			RowCount:       res.RowCount,
			TruncatedCells: res.TruncatedCells,
			TruncatedRows:  res.TruncatedRows,
		}
		if verdict != nil {
			est := verdict.EstimatedRows
			p.EstimatedScan = &est
		}
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(b, '\n'), nil
	case "md":
		return []byte(formatResultMD(res)), nil
	case "tsv":
		return []byte(formatResultTSV(res)), nil
	default:
		return nil, usageErr("--format 只能是 json、md 或 tsv")
	}
}

func formatResultMD(res *source.QueryResult) string {
	if len(res.Columns) == 0 {
		return "(无结果列)\n"
	}
	var sb strings.Builder
	sb.WriteString("| ")
	for i, c := range res.Columns {
		if i > 0 {
			sb.WriteString(" | ")
		}
		sb.WriteString(escapeMDCell(c))
	}
	sb.WriteString(" |\n|")
	for range res.Columns {
		sb.WriteString(" --- |")
	}
	sb.WriteString("\n")
	for _, row := range res.Rows {
		sb.WriteString("| ")
		for i, c := range res.Columns {
			if i > 0 {
				sb.WriteString(" | ")
			}
			sb.WriteString(escapeMDCell(formatScalar(row[c], "NULL")))
		}
		sb.WriteString(" |\n")
	}
	if len(res.Rows) == 0 {
		sb.WriteString("\n(0 行)\n")
	}
	return sb.String()
}

func formatResultTSV(res *source.QueryResult) string {
	if len(res.Columns) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, c := range res.Columns {
		if i > 0 {
			sb.WriteByte('\t')
		}
		sb.WriteString(escapeTSVCell(c))
	}
	sb.WriteByte('\n')
	for _, row := range res.Rows {
		for i, c := range res.Columns {
			if i > 0 {
				sb.WriteByte('\t')
			}
			sb.WriteString(escapeTSVCell(formatScalar(row[c], `\N`)))
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

type explainOutputPayload struct {
	Instance      string                `json:"instance"`
	Passed        bool                  `json:"passed"`
	EstimatedRows int64                 `json:"estimated_rows"`
	MaxScanRows   int64                 `json:"max_scan_rows"`
	Reasons       []string              `json:"reasons,omitempty"`
	Plan          []sqlguard.ExplainRow `json:"plan"`
}

func formatExplainOutput(instName string, verdict sqlguard.ExplainVerdict, format string) ([]byte, error) {
	switch format {
	case "json":
		p := explainOutputPayload{
			Instance:      instName,
			Passed:        verdict.Passed,
			EstimatedRows: verdict.EstimatedRows,
			MaxScanRows:   verdict.MaxScanRows,
			Reasons:       verdict.Reasons,
			Plan:          verdict.Plan,
		}
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(b, '\n'), nil
	case "md":
		var sb strings.Builder
		status := "PASS"
		if !verdict.Passed {
			status = "REJECT"
		}
		fmt.Fprintf(&sb, "EXPLAIN 判定: %s (instance=%s, estimated_rows=%d, max_scan_rows=%d)\n",
			status, instName, verdict.EstimatedRows, verdict.MaxScanRows)
		if len(verdict.Reasons) > 0 {
			sb.WriteString("拒绝原因:\n")
			for _, r := range verdict.Reasons {
				fmt.Fprintf(&sb, "- %s\n", r)
			}
		}
		sb.WriteByte('\n')
		tbl, _ := formatExplainTableMD(verdict.Plan)
		sb.WriteString(tbl)
		return []byte(sb.String()), nil
	case "tsv":
		var sb strings.Builder
		sb.WriteString("id\tselect_type\ttable\ttype\tkey\trows\textra\n")
		for _, r := range verdict.Plan {
			rowsStr := `\N`
			if r.Rows != nil {
				rowsStr = strconv.FormatInt(*r.Rows, 10)
			}
			fmt.Fprintf(&sb, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				escapeTSVCell(r.ID), escapeTSVCell(r.SelectType), escapeTSVCell(r.Table),
				escapeTSVCell(r.Type), escapeTSVCell(r.Key), rowsStr, escapeTSVCell(r.Extra))
		}
		return []byte(sb.String()), nil
	default:
		return nil, usageErr("--format 只能是 json、md 或 tsv")
	}
}

func formatExplainTableMD(plan []sqlguard.ExplainRow) (string, error) {
	if len(plan) == 0 {
		return "(无 EXPLAIN 记录)\n", nil
	}
	var sb strings.Builder
	sb.WriteString("| id | select_type | table | type | possible_keys | key | rows | extra |\n")
	sb.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, r := range plan {
		rowsStr := "NULL"
		if r.Rows != nil {
			rowsStr = strconv.FormatInt(*r.Rows, 10)
		}
		fmt.Fprintf(&sb, "| %s | %s | %s | %s | %s | %s | %s | %s |\n",
			escapeMDCell(r.ID), escapeMDCell(r.SelectType), escapeMDCell(r.Table),
			escapeMDCell(r.Type), escapeMDCell(r.PossibleKeys), escapeMDCell(r.Key),
			rowsStr, escapeMDCell(r.Extra))
	}
	return sb.String(), nil
}

func formatScalar(v any, nullStr string) string {
	if v == nil {
		return nullStr
	}
	return fmt.Sprint(v)
}

func escapeMDCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.ReplaceAll(s, "|", `\|`)
}

func escapeTSVCell(s string) string {
	s = strings.ReplaceAll(s, "\t", " ")
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.ReplaceAll(s, "\r", " ")
}

func writeOutputBytes(env *Env, body []byte, outFile string) error {
	if outFile != "" {
		if err := os.WriteFile(outFile, body, 0o644); err != nil {
			return err
		}
		env.logf("已写入 %s", outFile)
		return nil
	}
	_, err := env.Stdout.Write(body)
	return err
}
