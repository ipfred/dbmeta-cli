package mysql

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"dbmeta-cli/internal/config"
	"dbmeta-cli/internal/guard"
	"dbmeta-cli/internal/source"
	"dbmeta-cli/internal/sqlguard"
)

func TestOpenQueryRequiresAllowQuery(t *testing.T) {
	inst := &config.Instance{Host: "127.0.0.1", User: "u", Password: "p", AllowQuery: false}
	_, err := OpenQuery(context.Background(), inst, "order", Options{})
	if !errors.Is(err, guard.ErrNotAllowed) {
		t.Fatalf("want ErrNotAllowed, got %v", err)
	}
}

func TestOpenQueryChecksAllowDatabases(t *testing.T) {
	inst := &config.Instance{
		Host: "127.0.0.1", User: "u", Password: "p",
		AllowQuery: true, AllowDatabases: []string{"order"},
	}
	_, err := OpenQuery(context.Background(), inst, "secret", Options{})
	if !errors.Is(err, guard.ErrNotAllowed) {
		t.Fatalf("want ErrNotAllowed, got %v", err)
	}
}

func TestExplainMySQLAndTiDB(t *testing.T) {
	t.Run("mysql 8.0", func(t *testing.T) {
		db, mock := newMock(t)
		mock.ExpectExec(sqlReadOnly).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("SET SESSION max_execution_time = 10000").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery("EXPLAIN SELECT id FROM order_db.t_order WHERE id = 1 LIMIT 1").
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "select_type", "table", "partitions", "type", "possible_keys", "key", "key_len", "ref", "rows", "filtered", "extra",
			}).AddRow("1", "SIMPLE", "t_order", nil, "const", "PRIMARY", "PRIMARY", "8", "const", "1", "100.00", nil))

		qs, err := fromQueryDB(context.Background(), db, 10*time.Second, Options{})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := qs.Explain(context.Background(), "SELECT id FROM order_db.t_order WHERE id = 1 LIMIT 1")
		if err != nil {
			t.Fatal(err)
		}
		if len(plan) != 1 || plan[0].Type != "const" || plan[0].Key != "PRIMARY" || plan[0].Rows == nil || *plan[0].Rows != 1 {
			t.Fatalf("unexpected plan: %+v", plan)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("tidb explain format", func(t *testing.T) {
		db, mock := newMock(t)
		mock.ExpectExec(sqlReadOnly).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("SET SESSION max_execution_time = 10000").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery("EXPLAIN SELECT id FROM order_db.t_order WHERE status = 1 LIMIT 5").
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "estRows", "task", "access object", "operator info",
			}).
				AddRow("TableReader_7", "100.00", "root", "", "data:TableFullScan_6").
				AddRow("└─TableFullScan_6", "100.00", "cop[tikv]", "table:t_order", "keep order:false"))

		qs, err := fromQueryDB(context.Background(), db, 10*time.Second, Options{})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := qs.Explain(context.Background(), "SELECT id FROM order_db.t_order WHERE status = 1 LIMIT 5")
		if err != nil {
			t.Fatal(err)
		}
		v := sqlguard.EvaluateExplain(plan, 10000)
		if v.Passed {
			t.Fatalf("TiDB TableFullScan must fail strict gate: %+v", v)
		}
	})
}

func TestExecuteQueryTruncationAndTypes(t *testing.T) {
	db, mock := newMock(t)
	mock.ExpectExec(sqlReadOnly).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("SET SESSION max_execution_time = 10000").WillReturnResult(sqlmock.NewResult(0, 0))

	rows := sqlmock.NewRowsWithColumnDefinition(
		sqlmock.NewColumn("id").OfType("BIGINT", int64(0)),
		sqlmock.NewColumn("name").OfType("VARCHAR", ""),
		sqlmock.NewColumn("name").OfType("VARCHAR", ""),
		sqlmock.NewColumn("note").OfType("TEXT", ""),
	).
		AddRow([]byte("42"), []byte("你好世界这是一个很长的测试字符串"), nil, []byte("short")).
		AddRow([]byte("43"), []byte("ok"), []byte("dup"), []byte("ignored_extra_row"))

	mock.ExpectQuery("SELECT id, name, name, note FROM db.t LIMIT 2").WillReturnRows(rows)

	qs, err := fromQueryDB(context.Background(), db, 10*time.Second, Options{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := qs.ExecuteQuery(context.Background(), "SELECT id, name, name, note FROM db.t LIMIT 2", 1, 6)
	if err != nil {
		t.Fatal(err)
	}
	if res.RowCount != 1 || !res.TruncatedRows {
		t.Fatalf("row cap failed: %+v", res)
	}
	if res.TruncatedCells != 1 {
		t.Fatalf("TruncatedCells = %d, want 1", res.TruncatedCells)
	}
	if strings.Join(res.Columns, ",") != "id,name,name_2,note" {
		t.Fatalf("dedup columns = %v", res.Columns)
	}
	if res.Rows[0]["id"] != int64(42) {
		t.Errorf("id = %#v", res.Rows[0]["id"])
	}
	if res.Rows[0]["name_2"] != nil {
		t.Errorf("name_2 = %#v, want nil", res.Rows[0]["name_2"])
	}
	gotName, _ := res.Rows[0]["name"].(string)
	if !strings.HasPrefix(gotName, "你好世界这是…(共16字符)") {
		t.Errorf("truncated cell = %q", gotName)
	}
}

func TestFormatCellBinaryAndDecimal(t *testing.T) {
	v, trunc := formatCell([]byte{1, 2, 3, 4}, "BLOB", 200)
	if trunc || v != "<BINARY 4 bytes>" {
		t.Errorf("blob = %#v trunc=%v", v, trunc)
	}
	d, trunc := formatCell([]byte("123456.7890"), "DECIMAL", 200)
	if trunc || d != "123456.7890" {
		t.Errorf("decimal = %#v", d)
	}
}

func TestSampleTableStrategies(t *testing.T) {
	t.Run("single pk desc", func(t *testing.T) {
		db, mock := newMock(t)
		mock.ExpectExec(sqlReadOnly).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("SET SESSION max_execution_time = 10000").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(sqlTableType).WithArgs("order_db", "t_order").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_TYPE"}).AddRow("BASE TABLE"))
		mock.ExpectQuery(sqlPrimaryKeyCols).WithArgs("order_db", "t_order").
			WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME"}).AddRow("id"))
		mock.ExpectQuery("SELECT `id`, `status` FROM `order_db`.`t_order` ORDER BY `id` DESC LIMIT 5").
			WillReturnRows(sqlmock.NewRows([]string{"id", "status"}).AddRow([]byte("10"), []byte("paid")))

		qs, _ := fromQueryDB(context.Background(), db, 10*time.Second, Options{})
		sr, err := qs.SampleTable(context.Background(), "order_db", "t_order", source.SampleOptions{
			Limit: 5, Columns: []string{"id", "status"}, MaxCellLen: 200,
		})
		if err != nil {
			t.Fatal(err)
		}
		if sr.OrderMode != "pk_desc(id)" || sr.RowCount != 1 {
			t.Fatalf("unexpected sample result: %+v", sr)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("composite pk fallback", func(t *testing.T) {
		db, mock := newMock(t)
		mock.ExpectExec(sqlReadOnly).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("SET SESSION max_execution_time = 10000").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(sqlTableType).WithArgs("order_db", "t_rel").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_TYPE"}).AddRow("BASE TABLE"))
		mock.ExpectQuery(sqlPrimaryKeyCols).WithArgs("order_db", "t_rel").
			WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME"}).AddRow("a").AddRow("b"))
		mock.ExpectQuery("SELECT * FROM `order_db`.`t_rel` LIMIT 3").
			WillReturnRows(sqlmock.NewRows([]string{"a", "b"}).AddRow([]byte("1"), []byte("2")))

		qs, _ := fromQueryDB(context.Background(), db, 10*time.Second, Options{})
		sr, err := qs.SampleTable(context.Background(), "order_db", "t_rel", source.SampleOptions{Limit: 3})
		if err != nil {
			t.Fatal(err)
		}
		if sr.OrderMode != "default" {
			t.Fatalf("OrderMode = %q, want default", sr.OrderMode)
		}
	})

	t.Run("view rejected", func(t *testing.T) {
		db, mock := newMock(t)
		mock.ExpectExec(sqlReadOnly).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("SET SESSION max_execution_time = 10000").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(sqlTableType).WithArgs("order_db", "v_order").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_TYPE"}).AddRow("VIEW"))

		qs, _ := fromQueryDB(context.Background(), db, 10*time.Second, Options{})
		_, err := qs.SampleTable(context.Background(), "order_db", "v_order", source.SampleOptions{Limit: 5})
		if !errors.Is(err, sqlguard.ErrRejected) {
			t.Fatalf("want ErrRejected for VIEW, got %v", err)
		}
	})

	t.Run("missing table returns ErrNotFound", func(t *testing.T) {
		db, mock := newMock(t)
		mock.ExpectExec(sqlReadOnly).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("SET SESSION max_execution_time = 10000").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(sqlTableType).WithArgs("order_db", "nope").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_TYPE"}))

		qs, _ := fromQueryDB(context.Background(), db, 10*time.Second, Options{})
		_, err := qs.SampleTable(context.Background(), "order_db", "nope", source.SampleOptions{Limit: 5})
		if !errors.Is(err, source.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	})
}
