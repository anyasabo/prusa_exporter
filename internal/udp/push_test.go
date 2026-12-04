package udp

import (
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// fakeImport is the import endpoint of VictoriaMetrics. It keeps the decompressed bodies.
type fakeImport struct {
	mu     sync.Mutex
	bodies []string
	code   int
}

func (f *fakeImport) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body = zr
	}
	data, err := io.ReadAll(body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.bodies = append(f.bodies, string(data))
	if f.code != 0 {
		w.WriteHeader(f.code)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeImport) all() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.bodies, "")
}

func newTestPusher(t *testing.T, c *Collector, url string, opts PushOptions) (*Pusher, *prometheus.Registry) {
	t.Helper()
	opts.URL = url
	if opts.Timeout == 0 {
		opts.Timeout = 5 * time.Second
	}
	if opts.Interval == 0 {
		opts.Interval = time.Hour // The tests call flush.
	}
	reg := prometheus.NewRegistry()
	return c.EnablePush(opts, slog.New(slog.DiscardHandler), reg), reg
}

func TestPushEachPoint(t *testing.T) {
	t.Parallel()
	srv := &fakeImport{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c, _ := newTestCollector(t, Options{})
	p, reg := newTestPusher(t, c, ts.URL, PushOptions{Metrics: []string{"loadcell_value", "fan"}})

	// Three points of one series in one datagram. The last point is at the receive time.
	c.Handle(t.Context(), msg(
		"loadcell_value v=2713 0",
		"loadcell_value v=-5.5 3000",
		"temp_noz v=215.5 4000",
		`fan,fan="print" rpm=1500i,pwm=128i,on=T,mode="auto" 5000`,
		"loadcell_value v=2714 6000",
	), printer, t0)
	if err := p.flush(t.Context()); err != nil {
		t.Fatal(err)
	}

	want := `prusa_loadcell_value_raw{printer_address="192.168.1.10",printer_mac="AA:BB"} 2713 1699999999994
prusa_loadcell_value_raw{printer_address="192.168.1.10",printer_mac="AA:BB"} -5.5 1699999999997
prusa_fan_rpm_raw{fan="print",printer_address="192.168.1.10",printer_mac="AA:BB"} 1500 1699999999999
prusa_fan_pwm_raw{fan="print",printer_address="192.168.1.10",printer_mac="AA:BB"} 128 1699999999999
prusa_loadcell_value_raw{printer_address="192.168.1.10",printer_mac="AA:BB"} 2714 1700000000000
`
	if got := srv.all(); got != want {
		t.Errorf("pushed:\n%s\nwant:\n%s", got, want)
	}
	if got := testutil.ToFloat64(p.samples); got != 5 {
		t.Errorf("samples = %v, want 5", got)
	}
	// The scrape path still keeps the last value.
	compare(t, c, `
# HELP prusa_loadcell_value UDP metric "loadcell_value" from the printer firmware, float value.
# TYPE prusa_loadcell_value gauge
prusa_loadcell_value{printer_address="192.168.1.10",printer_mac="AA:BB"} 2714
`, "prusa_loadcell_value")
	if n, err := testutil.GatherAndCount(reg); err != nil || n == 0 {
		t.Errorf("GatherAndCount = %d, %v", n, err)
	}
}

func TestPushNoTimeUsesReceived(t *testing.T) {
	t.Parallel()
	srv := &fakeImport{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c, _ := newTestCollector(t, Options{})
	p, _ := newTestPusher(t, c, ts.URL, PushOptions{Metrics: []string{"loadcell_value"}})
	c.Handle(t.Context(), msg(`loadcell_value,tag="a\"b\\c" v=1`), printer, t0.Add(1500*time.Microsecond))
	if err := p.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := `prusa_loadcell_value_raw{printer_address="192.168.1.10",printer_mac="AA:BB",tag="a\"b\\c"} 1 1700000000001` + "\n"
	if got := srv.all(); got != want {
		t.Errorf("pushed:\n%s\nwant:\n%s", got, want)
	}
}

func TestPushEmptyBatchSendsNothing(t *testing.T) {
	t.Parallel()
	srv := &fakeImport{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c, _ := newTestCollector(t, Options{})
	p, _ := newTestPusher(t, c, ts.URL, PushOptions{Metrics: []string{"loadcell_value"}})
	c.Handle(t.Context(), msg("temp_noz v=1 0"), printer, t0)
	if err := p.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := srv.all(); got != "" {
		t.Errorf("pushed %q, want nothing", got)
	}
}

func TestPushErrorDropsBatch(t *testing.T) {
	t.Parallel()
	srv := &fakeImport{code: http.StatusBadRequest}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c, _ := newTestCollector(t, Options{})
	p, _ := newTestPusher(t, c, ts.URL, PushOptions{Metrics: []string{"loadcell_value"}})
	c.Handle(t.Context(), msg("loadcell_value v=1 0", "loadcell_value v=2 10"), printer, t0)
	if err := p.flush(t.Context()); err == nil {
		t.Fatal("flush succeeded, want an error")
	}
	if got := testutil.ToFloat64(p.errors); got != 1 {
		t.Errorf("errors = %v, want 1", got)
	}
	if got := testutil.ToFloat64(p.dropped); got != 2 {
		t.Errorf("dropped = %v, want 2", got)
	}
	// The next flush does not send the failed batch again.
	srv.mu.Lock()
	srv.code = 0
	srv.mu.Unlock()
	if err := p.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(srv.all(), "\n"); n != 2 {
		t.Errorf("%d lines, want the 2 lines of the failed post only", n)
	}
}

func TestPushBufferLimit(t *testing.T) {
	t.Parallel()
	srv := &fakeImport{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c, _ := newTestCollector(t, Options{})
	line := `prusa_loadcell_value_raw{printer_address="192.168.1.10",printer_mac="AA:BB"} 1 1700000000000` + "\n"
	p, _ := newTestPusher(t, c, ts.URL, PushOptions{Metrics: []string{"loadcell_value"}, MaxBytes: 2 * len(line)})
	c.Handle(t.Context(), msg("loadcell_value v=1 0", "loadcell_value v=1 0", "loadcell_value v=1 0"), printer, t0)
	if got := testutil.ToFloat64(p.dropped); got != 1 {
		t.Errorf("dropped = %v, want 1", got)
	}
	if err := p.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := srv.all(); got != line+line {
		t.Errorf("pushed:\n%s\nwant 2 lines", got)
	}
}

func TestPushRunFlushesAtStop(t *testing.T) {
	t.Parallel()
	srv := &fakeImport{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c, _ := newTestCollector(t, Options{})
	p, _ := newTestPusher(t, c, ts.URL, PushOptions{Metrics: []string{"loadcell_value"}, Interval: 10 * time.Millisecond})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	c.Handle(t.Context(), msg("loadcell_value v=1 0"), printer, t0)
	deadline := time.Now().Add(5 * time.Second)
	for srv.all() == "" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	c.Handle(t.Context(), msg("loadcell_value v=2 0"), printer, t0)
	cancel()
	<-done
	if got := strings.Count(srv.all(), "\n"); got != 2 {
		t.Errorf("pushed %d lines, want 2:\n%s", got, srv.all())
	}
}

// TestHandleAllocationsPush makes sure that the push adds no allocation to a datagram.
//
//nolint:paralleltest // testing.AllocsPerRun does not allow a parallel test.
func TestHandleAllocationsPush(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector adds allocations")
	}
	c, _ := newTestCollector(t, Options{EventMetrics: testEvents})
	// MaxBytes is large: the buffer does not grow after the first datagram.
	p, _ := newTestPusher(t, c, "http://127.0.0.1:1", PushOptions{Metrics: []string{"temp_noz", "fan", "loadcell", "heap"}, MaxBytes: 64 << 20})
	data := benchDatagram()
	ctx := t.Context()
	// Two flushes give both buffers the capacity of 100 datagrams. The posts fail, which
	// does not matter here.
	for range 3 {
		for range 100 {
			c.Handle(ctx, data, printer, t0)
		}
		_ = p.flush(ctx)
	}
	if n := testing.AllocsPerRun(100, func() { c.Handle(ctx, data, printer, t0) }); n > 1 {
		t.Errorf("Handle allocates %v times for each datagram, want 1 or less", n)
	}
}

// FuzzPush checks that the batch is valid Prometheus text, with one sample and one
// timestamp for each counted line. data is the rest of a point of the metric "m".
func FuzzPush(f *testing.F) {
	f.Add(`,a=b v=1 0`)
	f.Add(`,a="x\"y\\z" v=1i,w=2.5 10`)
	f.Add(`,a=x` + "\n" + `m,b=y v=NaN,s="str",e=T 5`)
	f.Add(`,a=x` + "\xff" + ` v=1 0`)
	f.Add(`,printer_mac=fake v=-Inf 0`)
	// The scrape path refuses these label sets. The push must refuse them too.
	f.Add(`,a=1,a=2 v=1 0`)
	f.Add(`,__name__=x v=1 0`)
	f.Fuzz(func(t *testing.T, data string) {
		c, _ := newTestCollector(t, Options{})
		c.EnablePush(PushOptions{URL: "http://127.0.0.1:1", Metrics: []string{"m"}}, slog.New(slog.DiscardHandler), prometheus.NewRegistry())
		c.Handle(t.Context(), msg("m"+data), printer, t0)
		batch, n := string(c.push.buf), c.push.samples
		if strings.Count(batch, "\n") != n {
			t.Fatalf("%d samples, but the batch has %d lines:\n%s", n, strings.Count(batch, "\n"), batch)
		}
		// The text parser refuses two lines of one series with the same labels. Parse
		// each line alone.
		for line := range strings.Lines(batch) {
			parser := expfmt.NewTextParser(model.LegacyValidation)
			mfs, err := parser.TextToMetricFamilies(strings.NewReader(line))
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			for _, mf := range mfs {
				for _, m := range mf.GetMetric() {
					if m.TimestampMs == nil {
						t.Errorf("no timestamp: %q", line)
					}
				}
			}
		}
	})
}

// TestPushStopDuringPost stops Run while a post waits for the server. The post must
// finish: its samples are not lost at shutdown.
func TestPushStopDuringPost(t *testing.T) {
	t.Parallel()
	arrived, release := make(chan struct{}), make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(arrived)
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()
	c, _ := newTestCollector(t, Options{})
	p, _ := newTestPusher(t, c, ts.URL, PushOptions{Metrics: []string{"loadcell_value"}, Interval: 10 * time.Millisecond})
	c.Handle(t.Context(), msg("loadcell_value v=1 0"), printer, t0)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	<-arrived
	cancel()
	time.Sleep(50 * time.Millisecond) // Give a cancelled request the time to fail.
	close(release)
	<-done
	if got := testutil.ToFloat64(p.samples); got != 1 {
		t.Errorf("samples = %v, want 1 (dropped %v)", got, testutil.ToFloat64(p.dropped))
	}
}
