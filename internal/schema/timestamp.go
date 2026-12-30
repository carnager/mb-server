package schema

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Timestamp returns the time the data in db is from.
func Timestamp(ctx context.Context, db *sql.DB) (time.Time, error) {
	var v string
	err := db.QueryRowContext(ctx, "SELECT value FROM mb_server_meta WHERE key = 'timestamp'").Scan(&v)
	if err != nil {
		return time.Time{}, fmt.Errorf("age of the data: %w", err)
	}
	return time.Parse("2006-01-02 15:04:05.999999-07", v)
}
