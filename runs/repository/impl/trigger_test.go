package impl

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/v2/runs/repository/interfaces"
)

// Triggers (de)activated together by UpdateTriggers share one NOW() updated_at, so the sort
// alone has ties; paging with LIMIT/OFFSET must still return every trigger exactly once.
func TestListTriggers_PagingWithTiedSortKeys(t *testing.T) {
	db := setupDB(t)
	t.Cleanup(func() { db.Exec("DELETE FROM triggers") })
	ctx := context.Background()

	const total = 40
	now := time.Now()
	for i := 0; i < total; i++ {
		_, err := db.ExecContext(ctx, `
			INSERT INTO triggers (project, domain, task_name, name, spec, task_version, active, deployed_at, updated_at)
			VALUES ('p', 'd', $1, $2, '\x00', 'v1', true, $3, $3)`,
			fmt.Sprintf("task-%d", i%3), fmt.Sprintf("trigger-%02d", (i*7)%total), now)
		require.NoError(t, err)
	}

	repo := NewTriggerRepo(db)
	for _, tc := range []struct {
		name string
		sort []interfaces.SortParameter
	}{
		{name: "default sort"},
		{name: "client sort", sort: []interfaces.SortParameter{NewSortParameter("updated_at", interfaces.SortOrderDescending)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(map[string]int, total)
			const pageSize = 3
			for offset := 0; offset < total; offset += pageSize {
				page, err := repo.ListTriggers(ctx, interfaces.ListResourceInput{
					Limit:          pageSize,
					Offset:         offset,
					SortParameters: tc.sort,
				})
				require.NoError(t, err)
				for _, tr := range page {
					seen[tr.TaskName+"/"+tr.Name]++
				}
			}
			require.Len(t, seen, total, "some triggers were never returned")
			for key, n := range seen {
				require.Equal(t, 1, n, "trigger %s returned on more than one page", key)
			}
		})
	}
}
