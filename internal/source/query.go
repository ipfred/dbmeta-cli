package source

import (
	"context"

	"dbmeta-cli/internal/sqlguard"
)

// QueryResult holds bounded rows returned from a controlled read-only query.
type QueryResult struct {
	Columns        []string         `json:"columns"`
	Rows           []map[string]any `json:"rows"`
	RowCount       int              `json:"row_count"`
	TruncatedCells int              `json:"truncated_cells"`
	TruncatedRows  bool             `json:"truncated_rows,omitempty"`
}

// SampleOptions configures table sample retrieval.
type SampleOptions struct {
	Limit      int
	Columns    []string
	MaxCellLen int
}

// SampleResult extends QueryResult with the ordering strategy used.
type SampleResult struct {
	QueryResult
	OrderMode string `json:"order_mode"`
}

// QuerySource is isolated from metadata Source so the metadata package's
// compile-time SQL allowlist invariant stays intact.
type QuerySource interface {
	Explain(ctx context.Context, sqlText string) ([]sqlguard.ExplainRow, error)
	ExecuteQuery(ctx context.Context, sqlText string, maxRows, maxCellLen int) (*QueryResult, error)
	SampleTable(ctx context.Context, db, table string, opts SampleOptions) (*SampleResult, error)
	Close() error
}
