package logs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/flyteorg/flyte/v2/dataproxy/config"
	stdconfig "github.com/flyteorg/flyte/v2/flytestdlib/config"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/logs/dataplane"
)

type lokiEntry struct {
	ts   time.Time
	line string
}

// lokiResponse builds a query_range response body with a single stream.
func lokiResponse(entries []lokiEntry) []byte {
	values := make([][]string, 0, len(entries))
	for _, e := range entries {
		values = append(values, []string{strconv.FormatInt(e.ts.UnixNano(), 10), e.line})
	}
	body := map[string]any{
		"status": "success",
		"data": map[string]any{
			"resultType": "streams",
			"result": []map[string]any{
				{"stream": map[string]string{"pod": "my-pod"}, "values": values},
			},
		},
	}
	raw, _ := json.Marshal(body)
	return raw
}

func newLokiTestConfig(url string) config.LokiConfig {
	cfg := config.DefaultLokiConfig()
	cfg.URL = url
	return cfg
}

func newLokiLogContext(start, end *time.Time) *core.LogContext {
	process := &core.ContainerContext_ProcessContext{}
	if start != nil {
		process.ContainerStartTime = timestamppb.New(*start)
	}
	if end != nil {
		process.ContainerEndTime = timestamppb.New(*end)
	}
	return &core.LogContext{
		PrimaryPodName: "my-pod",
		Pods: []*core.PodLogContext{{
			Namespace:            "flyte",
			PodName:              "my-pod",
			PrimaryContainerName: "main",
			Containers: []*core.ContainerContext{
				{ContainerName: "sidecar"},
				{ContainerName: "main", Process: process},
			},
		}},
	}
}

func collectLines(t *testing.T, s *LokiLogStreamer, logCtx *core.LogContext) ([]*dataplane.LogLine, error) {
	t.Helper()
	var got []*dataplane.LogLine
	err := s.fetch(context.Background(), logCtx, func(lines []*dataplane.LogLine) error {
		got = append(got, lines...)
		return nil
	})
	return got, err
}

func TestLokiLogStreamer_QueriesLokiFromLogContext(t *testing.T) {
	start := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)

	var gotReq *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReq = r.Clone(context.Background())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(lokiResponse([]lokiEntry{
			{ts: start.Add(time.Second), line: "hello"},
			{ts: start.Add(2 * time.Second), line: "world"},
		}))
	}))
	defer server.Close()

	cfg := newLokiTestConfig(server.URL)
	cfg.TenantID = "tenant-a"
	cfg.BasicAuth.Username = "user"
	cfg.BasicAuth.Password = "pass"
	cfg.TimePadding = stdconfig.Duration{Duration: time.Minute}

	streamer, err := NewLokiLogStreamer(cfg)
	require.NoError(t, err)

	lines, err := collectLines(t, streamer, newLokiLogContext(&start, &end))
	require.NoError(t, err)

	require.NotNil(t, gotReq)
	assert.Equal(t, "/loki/api/v1/query_range", gotReq.URL.Path)
	q := gotReq.URL.Query()
	assert.Equal(t, `{namespace="flyte", pod="my-pod", container="main"}`, q.Get("query"))
	assert.Equal(t, strconv.FormatInt(start.Add(-time.Minute).UnixNano(), 10), q.Get("start"))
	assert.Equal(t, strconv.FormatInt(end.Add(time.Minute).UnixNano(), 10), q.Get("end"))
	assert.Equal(t, "forward", q.Get("direction"))
	assert.Equal(t, strconv.Itoa(cfg.PageSize), q.Get("limit"))
	assert.Equal(t, "tenant-a", gotReq.Header.Get("X-Scope-OrgID"))
	user, pass, ok := gotReq.BasicAuth()
	assert.True(t, ok)
	assert.Equal(t, "user", user)
	assert.Equal(t, "pass", pass)

	require.Len(t, lines, 2)
	assert.Equal(t, "hello", lines[0].GetMessage())
	assert.Equal(t, start.Add(time.Second), lines[0].GetTimestamp().AsTime())
	assert.Equal(t, dataplane.LogLineOriginator_USER, lines[0].GetOriginator())
	assert.Equal(t, "world", lines[1].GetMessage())
}

func TestLokiLogStreamer_StopsAtMaxLines(t *testing.T) {
	start := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		entries := []lokiEntry{
			{ts: start.Add(time.Duration(requests*2-1) * time.Second), line: "x"},
			{ts: start.Add(time.Duration(requests*2) * time.Second), line: "y"},
		}
		_, _ = w.Write(lokiResponse(entries))
	}))
	defer server.Close()

	cfg := newLokiTestConfig(server.URL)
	cfg.PageSize = 2
	cfg.MaxLines = 3

	streamer, err := NewLokiLogStreamer(cfg)
	require.NoError(t, err)

	lines, err := collectLines(t, streamer, newLokiLogContext(&start, &end))
	require.NoError(t, err)
	assert.Len(t, lines, 3)
	assert.Equal(t, 2, requests)
}

func TestLokiLogStreamer_QueryWindow(t *testing.T) {
	streamer, err := NewLokiLogStreamer(newLokiTestConfig("http://loki"))
	require.NoError(t, err)
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	start := now.Add(-48 * time.Hour)
	finish := start.Add(5 * time.Minute)
	recent := now.Add(-time.Second)
	zero := time.Time{}
	for _, tc := range []struct {
		name          string
		start, finish *time.Time
		from, to      time.Time
	}{
		{"running", &start, nil, start.Add(-time.Minute), now},
		{"just finished", &start, &recent, start.Add(-time.Minute), now},
		{"finish only", nil, &finish, finish.Add(-time.Minute), finish.Add(time.Minute)},
		{"unset start", &zero, &finish, finish.Add(-time.Minute), finish.Add(time.Minute)},
		{"reversed", &finish, &start, zero, zero},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, container, err := GetPrimaryPodAndContainer(newLokiLogContext(tc.start, tc.finish))
			require.NoError(t, err)
			from, to, ok := streamer.queryWindow(container, now)
			assert.Equal(t, !tc.from.IsZero(), ok)
			assert.Equal(t, tc.from, from)
			assert.Equal(t, tc.to, to)
		})
	}
}

func TestLokiLogStreamer_NoTimestampsTriesNextStreamerWithoutQuery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unexpected Loki request without task timestamps")
	}))
	defer server.Close()
	loki, err := NewLokiLogStreamer(newLokiTestConfig(server.URL))
	require.NoError(t, err)
	next := &fakeLogStreamer{}
	err = NewFallbackLogStreamer(loki, next).TailLogs(context.Background(), newLokiLogContext(nil, nil), nil)
	require.NoError(t, err)
	assert.Equal(t, 1, next.calls)
}

func TestLokiLogStreamer_EmptyResultTriesNextStreamer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(lokiResponse(nil))
	}))
	defer server.Close()

	loki, err := NewLokiLogStreamer(newLokiTestConfig(server.URL))
	require.NoError(t, err)
	next := &fakeLogStreamer{}

	start := time.Now().Add(-time.Minute)
	err = NewFallbackLogStreamer(loki, next).TailLogs(context.Background(), newLokiLogContext(&start, nil), nil)

	require.NoError(t, err)
	assert.Equal(t, 1, next.calls)
}

func TestLokiLogStreamer_ServerErrorIsUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "too many outstanding requests", http.StatusTooManyRequests)
	}))
	defer server.Close()

	streamer, err := NewLokiLogStreamer(newLokiTestConfig(server.URL))
	require.NoError(t, err)

	start := time.Now().Add(-time.Minute)
	_, err = collectLines(t, streamer, newLokiLogContext(&start, nil))
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "429")
}

func TestNewLokiLogStreamer_RejectsBadConfig(t *testing.T) {
	cfg := newLokiTestConfig("")
	_, err := NewLokiLogStreamer(cfg)
	assert.Error(t, err, "missing URL")

	cfg = newLokiTestConfig("http://loki:3100")
	cfg.QueryTemplate = "{{ .Unclosed "
	_, err = NewLokiLogStreamer(cfg)
	assert.Error(t, err, "bad template")
}

func TestNewLokiLogStreamer_ReadsCredentialsFromFiles(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	passwordPath := filepath.Join(dir, "password")
	require.NoError(t, os.WriteFile(tokenPath, []byte("file-token\n"), 0o600))
	require.NoError(t, os.WriteFile(passwordPath, []byte("file-pass\n"), 0o600))

	t.Run("bearer token", func(t *testing.T) {
		cfg := newLokiTestConfig("http://loki:3100")
		cfg.BearerTokenPath = tokenPath
		streamer, err := NewLokiLogStreamer(cfg)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "http://loki:3100", nil)
		streamer.setAuth(req)
		assert.Equal(t, "Bearer file-token", req.Header.Get("Authorization"))
	})

	t.Run("basic auth password", func(t *testing.T) {
		cfg := newLokiTestConfig("http://loki:3100")
		cfg.BasicAuth.Username = "user"
		cfg.BasicAuth.PasswordPath = passwordPath
		streamer, err := NewLokiLogStreamer(cfg)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "http://loki:3100", nil)
		streamer.setAuth(req)
		user, pass, ok := req.BasicAuth()
		assert.True(t, ok)
		assert.Equal(t, "user", user)
		assert.Equal(t, "file-pass", pass)
	})

	t.Run("value and path together are rejected", func(t *testing.T) {
		cfg := newLokiTestConfig("http://loki:3100")
		cfg.BearerToken = "inline"
		cfg.BearerTokenPath = tokenPath
		_, err := NewLokiLogStreamer(cfg)
		assert.ErrorContains(t, err, "mutually exclusive")
	})

	t.Run("missing file is rejected", func(t *testing.T) {
		cfg := newLokiTestConfig("http://loki:3100")
		cfg.BasicAuth.PasswordPath = filepath.Join(dir, "absent")
		_, err := NewLokiLogStreamer(cfg)
		assert.ErrorContains(t, err, "basicAuth.passwordPath")
	})
}

func TestLokiLogStreamer_MissingPrimaryPodIsNotFound(t *testing.T) {
	streamer, err := NewLokiLogStreamer(newLokiTestConfig("http://loki:3100"))
	require.NoError(t, err)

	_, err = collectLines(t, streamer, &core.LogContext{})
	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestLokiLogStreamer_MergesMultipleStreamsInOrder(t *testing.T) {
	start := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := fmt.Sprintf(`{"status":"success","data":{"resultType":"streams","result":[
			{"stream":{"stream":"stderr"},"values":[["%d","err-2"]]},
			{"stream":{"stream":"stdout"},"values":[["%d","out-1"],["%d","out-3"]]}
		]}}`, start.Add(2*time.Second).UnixNano(), start.Add(1*time.Second).UnixNano(), start.Add(3*time.Second).UnixNano())
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	streamer, err := NewLokiLogStreamer(newLokiTestConfig(server.URL))
	require.NoError(t, err)

	lines, err := collectLines(t, streamer, newLokiLogContext(&start, &end))
	require.NoError(t, err)
	require.Len(t, lines, 3)
	assert.Equal(t, []string{"out-1", "err-2", "out-3"}, []string{lines[0].GetMessage(), lines[1].GetMessage(), lines[2].GetMessage()})
}

func TestLokiLogStreamer_KeepsTiedTimestampsAcrossPages(t *testing.T) {
	start := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	t1, t2, t3 := start.Add(1*time.Second), start.Add(2*time.Second), start.Add(3*time.Second)
	all := []lokiEntry{{ts: t1, line: "a"}, {ts: t2, line: "b"}, {ts: t2, line: "c"}, {ts: t2, line: "d"}, {ts: t3, line: "e"}}

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		from, _ := strconv.ParseInt(r.URL.Query().Get("start"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		var entries []lokiEntry
		for _, e := range all {
			if e.ts.UnixNano() >= from && len(entries) < limit {
				entries = append(entries, e)
			}
		}
		_, _ = w.Write(lokiResponse(entries))
	}))
	defer server.Close()

	cfg := newLokiTestConfig(server.URL)
	cfg.PageSize = 3
	cfg.TimePadding = stdconfig.Duration{}
	streamer, err := NewLokiLogStreamer(cfg)
	require.NoError(t, err)

	lines, err := collectLines(t, streamer, newLokiLogContext(&start, &end))
	require.NoError(t, err)

	got := make([]string, 0, len(lines))
	for _, l := range lines {
		got = append(got, l.GetMessage())
	}
	assert.Equal(t, []string{"a", "b", "c", "d", "e"}, got)
	assert.LessOrEqual(t, requests, 3)
}

func TestLokiLogStreamer_SkipsPastTimestampGroupLargerThanPage(t *testing.T) {
	start := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	t1, t2 := start.Add(1*time.Second), start.Add(2*time.Second)
	all := []lokiEntry{{ts: t1, line: "a"}, {ts: t1, line: "b"}, {ts: t1, line: "c"}, {ts: t2, line: "d"}}

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		from, _ := strconv.ParseInt(r.URL.Query().Get("start"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		var entries []lokiEntry
		for _, e := range all {
			if e.ts.UnixNano() >= from && len(entries) < limit {
				entries = append(entries, e)
			}
		}
		_, _ = w.Write(lokiResponse(entries))
	}))
	defer server.Close()

	cfg := newLokiTestConfig(server.URL)
	cfg.PageSize = 2
	cfg.TimePadding = stdconfig.Duration{}
	streamer, err := NewLokiLogStreamer(cfg)
	require.NoError(t, err)

	lines, err := collectLines(t, streamer, newLokiLogContext(&start, &end))
	require.NoError(t, err)

	got := make([]string, 0, len(lines))
	for _, l := range lines {
		got = append(got, l.GetMessage())
	}
	// "c" is unreachable with pageSize 2; the streamer must move on rather than loop.
	assert.Equal(t, []string{"a", "b", "d"}, got)
	assert.LessOrEqual(t, requests, 4)
}

func TestLokiLogStreamer_KeepsMessagePayloadVerbatim(t *testing.T) {
	start := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	lokiTS := start.Add(5 * time.Second)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(lokiResponse([]lokiEntry{{ts: lokiTS, line: "2026-11-01T10:00:00Z task failed\n"}}))
	}))
	defer server.Close()

	streamer, err := NewLokiLogStreamer(newLokiTestConfig(server.URL))
	require.NoError(t, err)

	lines, err := collectLines(t, streamer, newLokiLogContext(&start, &end))
	require.NoError(t, err)
	require.Len(t, lines, 1)
	assert.Equal(t, "2026-11-01T10:00:00Z task failed", lines[0].GetMessage())
}

func TestLokiLogStreamer_TiedTimestampsAcrossStreamsReorderedBetweenPages(t *testing.T) {
	start := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	t1, t2 := start.Add(1*time.Second), start.Add(2*time.Second)
	type entry struct {
		lokiEntry
		stream string
	}
	all := []entry{
		{lokiEntry{ts: t1, line: "a"}, "x"},
		{lokiEntry{ts: t2, line: "b"}, "y"},
		{lokiEntry{ts: t2, line: "c"}, "x"},
	}

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		from, _ := strconv.ParseInt(r.URL.Query().Get("start"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		byStream := map[string][][]string{}
		n := 0
		for _, e := range all {
			if e.ts.UnixNano() >= from && n < limit {
				byStream[e.stream] = append(byStream[e.stream], []string{strconv.FormatInt(e.ts.UnixNano(), 10), e.line})
				n++
			}
		}
		// Loki does not guarantee stream order between queries; flip it each time.
		order := []string{"y", "x"}
		if requests%2 == 0 {
			order = []string{"x", "y"}
		}
		var result []map[string]any
		for _, s := range order {
			if vals, ok := byStream[s]; ok {
				result = append(result, map[string]any{"stream": map[string]string{"stream": s}, "values": vals})
			}
		}
		raw, _ := json.Marshal(map[string]any{"status": "success", "data": map[string]any{"resultType": "streams", "result": result}})
		_, _ = w.Write(raw)
	}))
	defer server.Close()

	cfg := newLokiTestConfig(server.URL)
	cfg.PageSize = 2
	cfg.TimePadding = stdconfig.Duration{}
	streamer, err := NewLokiLogStreamer(cfg)
	require.NoError(t, err)

	lines, err := collectLines(t, streamer, newLokiLogContext(&start, &end))
	require.NoError(t, err)

	got := make([]string, 0, len(lines))
	for _, l := range lines {
		got = append(got, l.GetMessage())
	}
	assert.ElementsMatch(t, []string{"a", "b", "c"}, got)
}

func TestLokiLogStreamer_AcceptsStructuredMetadata(t *testing.T) {
	start := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	ts := strconv.FormatInt(start.Add(time.Second).UnixNano(), 10)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"pod":"my-pod"},"values":[[%q,"hello",{"trace_id":"abc"}]]}]}}`, ts)
	}))
	defer server.Close()

	streamer, err := NewLokiLogStreamer(newLokiTestConfig(server.URL))
	require.NoError(t, err)

	lines, err := collectLines(t, streamer, newLokiLogContext(&start, &end))
	require.NoError(t, err)
	require.Len(t, lines, 1)
	assert.Equal(t, "hello", lines[0].GetMessage())
}
