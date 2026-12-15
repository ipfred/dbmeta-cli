package sqlguard

import (
	"strings"
	"testing"
)

func int64Ptr(v int64) *int64 { return &v }

func TestEvaluateExplain(t *testing.T) {
	cases := []struct {
		name       string
		plan       []ExplainRow
		maxScan    int64
		wantPass   bool
		wantEst    int64
		wantSubstr string
	}{
		{
			name: "const primary key lookup",
			plan: []ExplainRow{
				{ID: "1", SelectType: "SIMPLE", Table: "t_order", Type: "const", Key: "PRIMARY", Rows: int64Ptr(1)},
			},
			maxScan:  10000,
			wantPass: true,
			wantEst:  1,
		},
		{
			name: "range index scan within threshold",
			plan: []ExplainRow{
				{ID: "1", SelectType: "SIMPLE", Table: "t_order", Type: "range", Key: "idx_created", Rows: int64Ptr(250)},
			},
			maxScan:  10000,
			wantPass: true,
			wantEst:  250,
		},
		{
			name: "reject ALL even for tiny table (strict mode)",
			plan: []ExplainRow{
				{ID: "1", SelectType: "SIMPLE", Table: "t_dict", Type: "ALL", Rows: int64Ptr(5)},
			},
			maxScan:    10000,
			wantPass:   false,
			wantEst:    5,
			wantSubstr: "禁止全表扫描(type=ALL)",
		},
		{
			name: "reject index full scan (strict mode)",
			plan: []ExplainRow{
				{ID: "1", SelectType: "SIMPLE", Table: "t_order", Type: "index", Key: "PRIMARY", Rows: int64Ptr(50)},
			},
			maxScan:    10000,
			wantPass:   false,
			wantEst:    50,
			wantSubstr: "禁止全索引扫描(type=index)",
		},
		{
			name: "reject missing key on ref",
			plan: []ExplainRow{
				{ID: "1", SelectType: "SIMPLE", Table: "t_order", Type: "ref", Key: "", Rows: int64Ptr(10)},
			},
			maxScan:    10000,
			wantPass:   false,
			wantSubstr: "未命中索引",
		},
		{
			name: "reject single step exceeding maxScanRows",
			plan: []ExplainRow{
				{ID: "1", SelectType: "SIMPLE", Table: "t_order", Type: "ref", Key: "idx_status", Rows: int64Ptr(10001)},
			},
			maxScan:    10000,
			wantPass:   false,
			wantSubstr: "超过上限 10000",
		},
		{
			name: "reject join product exceeding maxScanRows",
			plan: []ExplainRow{
				{ID: "1", SelectType: "SIMPLE", Table: "a", Type: "ref", Key: "idx_a", Rows: int64Ptr(200)},
				{ID: "1", SelectType: "SIMPLE", Table: "b", Type: "ref", Key: "idx_b", Rows: int64Ptr(100)},
			},
			maxScan:    10000,
			wantPass:   false,
			wantEst:    10001,
			wantSubstr: "总预估扫描行数",
		},
		{
			name: "allow join product within threshold",
			plan: []ExplainRow{
				{ID: "1", SelectType: "SIMPLE", Table: "a", Type: "ref", Key: "idx_a", Rows: int64Ptr(50)},
				{ID: "1", SelectType: "SIMPLE", Table: "b", Type: "eq_ref", Key: "PRIMARY", Rows: int64Ptr(1)},
			},
			maxScan:  10000,
			wantPass: true,
			wantEst:  50,
		},
		{
			name: "allow union with UNION RESULT",
			plan: []ExplainRow{
				{ID: "1", SelectType: "PRIMARY", Table: "t1", Type: "const", Key: "PRIMARY", Rows: int64Ptr(1)},
				{ID: "2", SelectType: "UNION", Table: "t2", Type: "ref", Key: "idx_u", Rows: int64Ptr(12)},
				{ID: "", SelectType: "UNION RESULT", Table: "<union1,2>", Type: "ALL", Rows: nil},
			},
			maxScan:  10000,
			wantPass: true,
			wantEst:  13,
		},
		{
			name: "allow optimizer short circuit impossible where",
			plan: []ExplainRow{
				{ID: "1", SelectType: "SIMPLE", Type: "", Rows: nil, Extra: "Impossible WHERE noticed after reading const tables"},
			},
			maxScan:  10000,
			wantPass: true,
			wantEst:  0,
		},
		{
			name:       "reject empty plan",
			plan:       nil,
			maxScan:    10000,
			wantPass:   false,
			wantSubstr: "未返回任何执行计划",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := EvaluateExplain(tc.plan, tc.maxScan)
			if v.Passed != tc.wantPass {
				t.Fatalf("Passed = %v, want %v (reasons=%v)", v.Passed, tc.wantPass, v.Reasons)
			}
			if tc.wantEst != 0 && v.EstimatedRows != tc.wantEst {
				t.Errorf("EstimatedRows = %d, want %d", v.EstimatedRows, tc.wantEst)
			}
			if tc.wantSubstr != "" && !strings.Contains(strings.Join(v.Reasons, "; "), tc.wantSubstr) {
				t.Errorf("reasons %v lack %q", v.Reasons, tc.wantSubstr)
			}
		})
	}
}
