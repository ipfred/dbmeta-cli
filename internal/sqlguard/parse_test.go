package sqlguard

import (
	"errors"
	"strings"
	"testing"
)

func TestParseAcceptedQueries(t *testing.T) {
	cases := []struct {
		name      string
		sql       string
		defaultDB string
		wantDBs   []string
		wantLimit int
		wantOff   int64
		wantAgg   bool
	}{
		{
			name:      "simple indexed select with db qualifier",
			sql:       "SELECT id, status FROM order_db.t_order WHERE id = 123 LIMIT 10;",
			wantDBs:   []string{"order_db"},
			wantLimit: 10,
		},
		{
			name:      "bare table with default db",
			sql:       "SELECT * FROM t_order WHERE user_id = 5 LIMIT 20 OFFSET 40",
			defaultDB: "order_db",
			wantDBs:   []string{"order_db"},
			wantLimit: 20,
			wantOff:   40,
		},
		{
			name:      "cross db join",
			sql:       "SELECT a.id, b.name FROM db1.t1 a JOIN db2.t2 b ON a.id = b.id WHERE a.id = 1 LIMIT 5",
			wantDBs:   []string{"db1", "db2"},
			wantLimit: 5,
		},
		{
			name:      "non-recursive CTE does not require db on cte alias",
			sql:       "WITH recent AS (SELECT id FROM order_db.t_order WHERE user_id = 1 LIMIT 5) SELECT * FROM recent LIMIT 5",
			wantDBs:   []string{"order_db"},
			wantLimit: 5,
		},
		{
			name:      "union with outer limit",
			sql:       "(SELECT id FROM order_db.t1 WHERE id = 1) UNION ALL (SELECT id FROM order_db.t2 WHERE id = 2) LIMIT 10",
			wantDBs:   []string{"order_db"},
			wantLimit: 10,
		},
		{
			name:    "pure count aggregate without limit",
			sql:     "SELECT COUNT(*) AS cnt FROM order_db.t_order WHERE status = 1",
			wantDBs: []string{"order_db"},
			wantAgg: true,
		},
		{
			name:    "pure multi aggregate with expression",
			sql:     "SELECT COUNT(DISTINCT user_id), COALESCE(SUM(amount), 0), 'ok' FROM order_db.t_order WHERE dt = '2026-01-01'",
			wantDBs: []string{"order_db"},
			wantAgg: true,
		},
		{
			name:      "select dual",
			sql:       "SELECT 1 FROM DUAL LIMIT 1",
			wantDBs:   []string{},
			wantLimit: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pq, err := Parse(tc.sql, tc.defaultDB)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if strings.Join(pq.Databases, ",") != strings.Join(tc.wantDBs, ",") {
				t.Errorf("databases = %v, want %v", pq.Databases, tc.wantDBs)
			}
			if pq.Limit != tc.wantLimit || pq.Offset != tc.wantOff || pq.IsPureAggregate != tc.wantAgg {
				t.Errorf("got limit=%d off=%d agg=%v, want limit=%d off=%d agg=%v",
					pq.Limit, pq.Offset, pq.IsPureAggregate, tc.wantLimit, tc.wantOff, tc.wantAgg)
			}
			if err := CheckLimits(pq, 200, 10000); err != nil {
				t.Errorf("CheckLimits failed: %v", err)
			}
		})
	}
}

func TestParseRejectsUnsafeSQL(t *testing.T) {
	cases := []struct {
		name      string
		sql       string
		defaultDB string
	}{
		{"empty", "   ; ", ""},
		{"multi statement", "SELECT 1 LIMIT 1; DROP TABLE order_db.t_order", ""},
		{"multi select", "SELECT 1 LIMIT 1; SELECT 2 LIMIT 1", ""},
		{"insert", "INSERT INTO order_db.t_order VALUES (1)", ""},
		{"update", "UPDATE order_db.t_order SET status = 1 WHERE id = 1", ""},
		{"delete", "DELETE FROM order_db.t_order WHERE id = 1", ""},
		{"ddl drop", "DROP TABLE order_db.t_order", ""},
		{"show", "SHOW TABLES", ""},
		{"set", "SET SESSION wait_timeout = 1", ""},
		{"explain", "EXPLAIN SELECT * FROM order_db.t_order LIMIT 1", ""},
		{"for update", "SELECT * FROM order_db.t_order WHERE id = 1 LIMIT 1 FOR UPDATE", ""},
		{"lock in share mode", "SELECT * FROM order_db.t_order WHERE id = 1 LIMIT 1 LOCK IN SHARE MODE", ""},
		{"subquery for update", "SELECT * FROM (SELECT id FROM order_db.t_order WHERE id = 1 FOR UPDATE) x LIMIT 1", ""},
		{"into outfile", "SELECT * FROM order_db.t_order WHERE id = 1 LIMIT 1 INTO OUTFILE '/tmp/x'", ""},
		{"into dumpfile", "SELECT * FROM order_db.t_order WHERE id = 1 LIMIT 1 INTO DUMPFILE '/tmp/x'", ""},
		{"into var", "SELECT id INTO @x FROM order_db.t_order WHERE id = 1 LIMIT 1", ""},
		{"recursive cte", "WITH RECURSIVE c AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM c WHERE n < 5) SELECT * FROM c LIMIT 5", ""},
		{"sleep", "SELECT SLEEP(10) FROM order_db.t_order WHERE id = 1 LIMIT 1", ""},
		{"benchmark", "SELECT BENCHMARK(1000000, MD5('a')) LIMIT 1", ""},
		{"load_file", "SELECT LOAD_FILE('/etc/passwd') LIMIT 1", ""},
		{"get_lock", "SELECT GET_LOCK('a', 10) LIMIT 1", ""},
		{"system schema mysql", "SELECT user FROM mysql.user LIMIT 5", ""},
		{"system schema info", "SELECT * FROM information_schema.TABLES LIMIT 5", ""},
		{"system schema perf", "SELECT * FROM performance_schema.threads LIMIT 5", ""},
		{"system schema sys", "SELECT * FROM sys.version LIMIT 5", ""},
		{"system schema default db", "SELECT * FROM user LIMIT 5", "mysql"},
		{"missing db qualifier", "SELECT * FROM t_order WHERE id = 1 LIMIT 5", ""},
		{"three part table", "SELECT * FROM cat.order_db.t_order LIMIT 5", ""},
		{"user var assignment", "SELECT @x := 1, id FROM order_db.t_order WHERE id = 1 LIMIT 1", ""},
		{"negative or zero limit", "SELECT * FROM order_db.t_order WHERE id = 1 LIMIT 0", ""},
		{"bind var limit", "SELECT * FROM order_db.t_order WHERE id = 1 LIMIT ?", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.sql, tc.defaultDB)
			if !errors.Is(err, ErrRejected) {
				t.Fatalf("expected ErrRejected for %q, got: %v", tc.sql, err)
			}
		})
	}
}

func TestCheckLimitsStrict(t *testing.T) {
	rejectCases := []struct {
		name string
		sql  string
	}{
		{"missing limit on select", "SELECT id FROM order_db.t_order WHERE id = 1"},
		{"missing limit on group by", "SELECT status, COUNT(*) FROM order_db.t_order GROUP BY status"},
		{"missing limit on mixed col and agg", "SELECT id, COUNT(*) FROM order_db.t_order"},
		{"missing limit on window func", "SELECT COUNT(*) OVER () FROM order_db.t_order"},
		{"missing limit on select star", "SELECT * FROM order_db.t_order"},
		{"missing limit on union", "(SELECT id FROM order_db.t1 LIMIT 5) UNION (SELECT id FROM order_db.t2 LIMIT 5)"},
		{"limit exceeds maxLimit", "SELECT id FROM order_db.t_order WHERE id > 0 LIMIT 201"},
		{"offset plus limit exceeds maxScanRows", "SELECT id FROM order_db.t_order WHERE id > 0 LIMIT 100 OFFSET 9950"},
		{"pure aggregate with over-limit", "SELECT COUNT(*) FROM order_db.t_order LIMIT 500"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			pq, err := Parse(tc.sql, "")
			if err != nil {
				t.Fatalf("Parse unexpected err: %v", err)
			}
			if err := CheckLimits(pq, 200, 10000); !errors.Is(err, ErrRejected) {
				t.Fatalf("CheckLimits(%q): want ErrRejected, got %v", tc.sql, err)
			}
		})
	}
}
