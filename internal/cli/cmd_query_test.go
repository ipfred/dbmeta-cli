package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dbmeta-cli/internal/config"
	"dbmeta-cli/internal/source"
	"dbmeta-cli/internal/sqlguard"
)

func (h *harness) enableQuery(name string, maxScan int64, maxLimit int) {
	h.t.Helper()
	c, err := config.Load(h.dbmetaDir())
	if err != nil {
		h.t.Fatal(err)
	}
	inst := c.Instances[name]
	inst.AllowQuery = true
	if maxScan > 0 {
		inst.MaxScanRows = maxScan
	}
	if maxLimit > 0 {
		inst.MaxLimit = maxLimit
	}
	if err := config.Save(h.dbmetaDir(), c); err != nil {
		h.t.Fatal(err)
	}
}

func TestAllowQueryDefaultDisabledAndInstanceFlags(t *testing.T) {
	h := newHarness(t)
	h.addOrder()

	// instance list shows allow_query disabled by default.
	out := h.mustRun("instance", "list")
	if !strings.Contains(out, "关闭") {
		t.Errorf("instance list should show 查数据=关闭:\n%s", out)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(h.mustRun("instance", "list", "--json")), &rows); err != nil {
		t.Fatal(err)
	}
	if rows[0]["allow_query"] != false {
		t.Errorf("allow_query = %v, want false", rows[0]["allow_query"])
	}

	// Both table sample and query must fail with ExitNotAllowed (7) before opening DB.
	if code := h.run("table", "sample", "-i", "order_prod", "order.t_order"); code != ExitNotAllowed || h.queryOpens != 0 {
		t.Fatalf("sample exit=%d opens=%d stderr=%s", code, h.queryOpens, h.stderr.String())
	}
	if code := h.run("query", "-i", "order_prod", "SELECT id FROM `order`.t_order WHERE id = 1 LIMIT 1"); code != ExitNotAllowed || h.queryOpens != 0 {
		t.Fatalf("query exit=%d opens=%d stderr=%s", code, h.queryOpens, h.stderr.String())
	}

	// Enable query, verify instance add --force keeps it when host/port/user unchanged,
	// and drops it when host changes.
	h.enableQuery("order_prod", 5000, 100)
	if out := h.mustRun("instance", "list"); !strings.Contains(out, "允许") {
		t.Errorf("instance list should show 允许:\n%s", out)
	}
	h.mustRun("instance", "add", "order_prod", "--host", "10.0.0.12", "--port", "3306", "--user", "readonly", "--force")
	c, _ := config.Load(h.dbmetaDir())
	if !c.Instances["order_prod"].AllowQuery || c.Instances["order_prod"].MaxScanRows != 5000 {
		t.Errorf("force with same target should preserve query config: %+v", c.Instances["order_prod"])
	}
	h.mustRun("instance", "add", "order_prod", "--host", "10.0.0.99", "--port", "3306", "--user", "readonly", "--force")
	c, _ = config.Load(h.dbmetaDir())
	if c.Instances["order_prod"].AllowQuery || c.Instances["order_prod"].MaxScanRows != 0 {
		t.Errorf("force with changed host must reset query config: %+v", c.Instances["order_prod"])
	}
}

func TestQueryRoutingAndDisambiguation(t *testing.T) {
	h := newHarness(t)
	h.mustRun("instance", "add", "prod", "--host", "10.0.0.1", "--user", "u", "--env", "prod")
	h.mustRun("instance", "add", "test", "--host", "10.0.0.2", "--user", "u", "--env", "test")
	h.setPassword("prod", "pw")
	h.setPassword("test", "pw")
	h.dbs["10.0.0.1"] = []string{"order_db"}
	h.dbs["10.0.0.2"] = []string{"order_db"}
	h.mustRun("db", "sync")

	// 1. Neither instance has allow_query -> ExitNotAllowed (7).
	if code := h.run("query", "SELECT id FROM order_db.t_order WHERE id = 1 LIMIT 1"); code != ExitNotAllowed {
		t.Fatalf("both disabled: exit=%d stderr=%s", code, h.stderr.String())
	}

	// 2. Only test has allow_query -> auto-routes to test.
	h.enableQuery("test", 0, 0)
	out := h.mustRun("query", "SELECT id FROM order_db.t_order WHERE id = 1 LIMIT 1")
	if !strings.Contains(h.stderr.String(), "routed to instance test") || !strings.Contains(out, `"instance": "test"`) {
		t.Errorf("auto-route failed: out=%s stderr=%s", out, h.stderr.String())
	}

	// 3. Both have allow_query -> ExitUsage (2) requiring -i.
	h.enableQuery("prod", 0, 0)
	if code := h.run("query", "SELECT id FROM order_db.t_order WHERE id = 1 LIMIT 1"); code != ExitUsage || !strings.Contains(h.stderr.String(), "-i") {
		t.Fatalf("multi-enabled: exit=%d stderr=%s", code, h.stderr.String())
	}

	// 4. Explicit -i resolves disambiguation.
	out = h.mustRun("query", "-i", "prod", "SELECT id FROM order_db.t_order WHERE id = 1 LIMIT 1")
	if !strings.Contains(out, `"instance": "prod"`) {
		t.Errorf("pinned -i failed: %s", out)
	}
}

func TestQueryASTAndExplainStrictGate(t *testing.T) {
	h := newHarness(t)
	h.addOrder()
	h.enableQuery("order_prod", 1000, 50)
	h.dbs["10.0.0.12"] = []string{"order"}
	h.mustRun("db", "sync")

	// Static AST rejections (Exit 8, zero DB opens).
	staticBad := []string{
		"DELETE FROM `order`.t_order WHERE id = 1",
		"SELECT * FROM `order`.t_order WHERE id = 1", // missing LIMIT
		"SELECT * FROM `order`.t_order WHERE id = 1 LIMIT 51", // > max_limit 50
		"SELECT * FROM `order`.t_order WHERE id = 1 FOR UPDATE LIMIT 1",
		"SELECT * FROM mysql.user LIMIT 1",
	}
	for _, sqlText := range staticBad {
		h.queryOpens = 0
		if code := h.run("query", sqlText); code != ExitQueryRejected || h.queryOpens != 0 {
			t.Errorf("SQL %q: exit=%d opens=%d stderr=%s", sqlText, code, h.queryOpens, h.stderr.String())
		}
	}

	// EXPLAIN strict rejection: ALL scan even with 3 rows.
	rows3 := int64(3)
	h.explainPlan = []sqlguard.ExplainRow{{ID: "1", SelectType: "SIMPLE", Table: "t_order", Type: "ALL", Rows: &rows3}}
	if code := h.run("query", "SELECT * FROM `order`.t_order WHERE status = 1 LIMIT 5"); code != ExitQueryRejected {
		t.Fatalf("ALL scan: exit=%d stderr=%s", code, h.stderr.String())
	}
	if len(h.executed) != 0 || !strings.Contains(h.stderr.String(), "禁止全表扫描") || !strings.Contains(h.stderr.String(), "EXPLAIN 执行计划") {
		t.Errorf("unexpected execution or stderr: executed=%v stderr=%s", h.executed, h.stderr.String())
	}

	// EXPLAIN strict rejection: index full scan.
	h.explainPlan = []sqlguard.ExplainRow{{ID: "1", SelectType: "SIMPLE", Table: "t_order", Type: "index", Key: "PRIMARY", Rows: &rows3}}
	if code := h.run("query", "SELECT id FROM `order`.t_order ORDER BY id DESC LIMIT 5"); code != ExitQueryRejected {
		t.Fatalf("index scan: exit=%d", code)
	}

	// --explain mode outputs verdict & plan without executing query.
	h.explainPlan = []sqlguard.ExplainRow{{ID: "1", SelectType: "SIMPLE", Table: "t_order", Type: "const", Key: "PRIMARY", Rows: &rows3}}
	h.executed = nil
	out := h.mustRun("query", "--explain", "SELECT id FROM `order`.t_order WHERE id = 1 LIMIT 1")
	if len(h.executed) != 0 || !strings.Contains(out, `"passed": true`) {
		t.Errorf("--explain should pass without executing: executed=%v out=%s", h.executed, out)
	}
	mdOut := h.mustRun("query", "--explain", "SELECT id FROM `order`.t_order WHERE id = 1 LIMIT 1", "--format", "md")
	if !strings.Contains(mdOut, "EXPLAIN 判定: PASS") {
		t.Errorf("--explain md = %s", mdOut)
	}

	// --explain on rejected plan prints plan to stdout AND exits 8.
	h.explainPlan = []sqlguard.ExplainRow{{ID: "1", SelectType: "SIMPLE", Table: "t_order", Type: "ALL", Rows: &rows3}}
	if code := h.run("query", "--explain", "SELECT id FROM `order`.t_order WHERE status = 1 LIMIT 1"); code != ExitQueryRejected || !strings.Contains(h.stdout.String(), `"passed": false`) {
		t.Errorf("--explain reject: code=%d stdout=%s", code, h.stdout.String())
	}
}

func TestQueryInputSourcesAndFormats(t *testing.T) {
	h := newHarness(t)
	h.addOrder()
	h.enableQuery("order_prod", 10000, 200)
	h.dbs["10.0.0.12"] = []string{"order"}
	h.mustRun("db", "sync")

	// 1. -d default db + -f - (stdin) + TSV output.
	h.stdin.Reset()
	h.stdin.WriteString("SELECT id, status FROM t_order WHERE id = 1 LIMIT 1")
	out := h.mustRun("query", "-d", "order", "-f", "-", "--format", "tsv")
	if !strings.Contains(out, "id\tstatus\n1\tpaid\n") {
		t.Errorf("tsv output = %q", out)
	}

	// 2. -f file + MD output + -o output file.
	sqlFile := filepath.Join(t.TempDir(), "q.sql")
	if err := os.WriteFile(sqlFile, []byte("SELECT id, status FROM `order`.t_order WHERE id = 1 LIMIT 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(t.TempDir(), "res.md")
	if got := h.mustRun("query", "-f", sqlFile, "--format", "md", "-o", outFile); got != "" {
		t.Errorf("-o should leave stdout empty, got %q", got)
	}
	b, _ := os.ReadFile(outFile)
	if !strings.Contains(string(b), "| id | status |") || !strings.Contains(string(b), "| 1 | paid |") {
		t.Errorf("md file = %q", string(b))
	}
}

func TestTableSampleCommand(t *testing.T) {
	h := newHarness(t)
	h.addOrder()
	h.enableQuery("order_prod", 10000, 10)
	h.dbs["10.0.0.12"] = []string{"order"}
	h.mustRun("db", "sync")

	// Valid sample with --cols and default json format.
	out := h.mustRun("table", "sample", "order.t_order", "-n", "3", "--cols", "id, user_id")
	if !strings.Contains(out, `"order_mode": "pk_desc(id)"`) || !strings.Contains(out, `"v_user_id"`) {
		t.Errorf("sample output = %s", out)
	}
	if !strings.Contains(h.stderr.String(), "order=pk_desc(id)") {
		t.Errorf("stderr = %s", h.stderr.String())
	}

	// Must NEVER write any cache files under .dbmeta/<inst>.
	if _, err := os.Stat(filepath.Join(h.dbmetaDir(), "order_prod")); !os.IsNotExist(err) {
		t.Errorf("table sample must not create cache directory")
	}

	// -n exceeding instance max_limit (10) rejected with Exit 8 before DB open.
	h.queryOpens = 0
	if code := h.run("table", "sample", "order.t_order", "-n", "11"); code != ExitQueryRejected || h.queryOpens != 0 {
		t.Errorf("over limit: code=%d opens=%d", code, h.queryOpens)
	}

	// VIEW rejected with Exit 8.
	h.sampleErr = fmt.Errorf("%w: order.v_order 是视图(VIEW)", sqlguard.ErrRejected)
	if code := h.run("table", "sample", "order.v_order"); code != ExitQueryRejected {
		t.Errorf("view reject: code=%d stderr=%s", code, h.stderr.String())
	}

	// Missing table -> Exit 4.
	h.sampleErr = fmt.Errorf("%w: order.missing", source.ErrNotFound)
	if code := h.run("table", "sample", "order.missing"); code != ExitNotFound {
		t.Errorf("missing table: code=%d", code)
	}
}
