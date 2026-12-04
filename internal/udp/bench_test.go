package udp

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// benchDatagram is about 1 KB with 20 points, like a full firmware buffer.
func benchDatagram() []byte {
	var b strings.Builder
	b.WriteString("<14>1 - 10:9c:70:00:00:01 buddy - - - msg=1,tm=123456,v=4 ")
	for i := range 20 {
		switch i % 4 {
		case 0:
			fmt.Fprintf(&b, "temp_noz v=215.%d %d\n", i, i*1000)
		case 1:
			fmt.Fprintf(&b, "fan,fan=print rpm=%di,pwm=128i %d\n", 1500+i, i*1000)
		case 2:
			fmt.Fprintf(&b, "loadcell,t=%d v=%d.5 %d\n", i%3, i, i*1000)
		default:
			fmt.Fprintf(&b, "heap free=%di,total=%di %d\n", 50000+i, 131072, i*1000)
		}
	}
	return []byte(b.String())
}

func BenchmarkHandle(b *testing.B) {
	c, _ := newTestCollector(b, Options{EventMetrics: testEvents})
	data := benchDatagram()
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		c.Handle(b.Context(), data, printer, t0)
	}
}

func BenchmarkCollect(b *testing.B) {
	c, _ := newTestCollector(b, Options{})
	c.Handle(b.Context(), benchDatagram(), printer, t0)
	b.ReportAllocs()
	for b.Loop() {
		testutil.CollectAndCount(c)
	}
}

// TestHandleAllocations makes sure that a datagram for known series allocates only
// the copy of the datagram. The exporter can run on a very small host.
//
//nolint:paralleltest // testing.AllocsPerRun does not allow a parallel test.
func TestHandleAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector adds allocations")
	}
	c, _ := newTestCollector(t, Options{EventMetrics: testEvents})
	data := benchDatagram()
	ctx := t.Context()
	c.Handle(ctx, data, printer, t0) // make the series
	if n := testing.AllocsPerRun(100, func() { c.Handle(ctx, data, printer, t0) }); n > 1 {
		t.Errorf("Handle allocates %v times for each datagram, want 1 or less", n)
	}
}

// BenchmarkHandlePush pushes all metrics of the datagram. A flush after each 100
// datagrams keeps the batch small. The posts fail, which does not matter here.
func BenchmarkHandlePush(b *testing.B) {
	c, _ := newTestCollector(b, Options{EventMetrics: testEvents})
	p := c.EnablePush(PushOptions{URL: "http://127.0.0.1:1", Metrics: []string{"temp_noz", "fan", "loadcell", "heap"}, Interval: time.Hour, Timeout: time.Second, MaxBytes: 64 << 20},
		slog.New(slog.DiscardHandler), prometheus.NewRegistry())
	data := benchDatagram()
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		c.Handle(b.Context(), data, printer, t0)
		if i++; i%100 == 0 {
			b.StopTimer()
			_ = p.flush(b.Context())
			b.StartTimer()
		}
	}
}
