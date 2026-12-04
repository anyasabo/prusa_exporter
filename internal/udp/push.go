package udp

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/anyasabo/prusa_exporter/v3/internal/logging"
)

// pushSuffix is the suffix of the pushed series. The scrape path has a series with the
// name without the suffix. The same name for both would make each query ambiguous.
const pushSuffix = "_raw"

// Default push settings.
const (
	DefaultPushInterval = time.Second
	DefaultPushTimeout  = 10 * time.Second
	// DefaultPushMaxBytes is the size limit of one batch. A sample is approximately
	// 100 bytes, so 4 MiB is approximately 2 minutes of a metric at 320 samples each second.
	DefaultPushMaxBytes = 4 << 20
)

// PushOptions are the settings of a Pusher.
type PushOptions struct {
	// URL is the import URL in the Prometheus text format, for example the
	// /api/v1/import/prometheus endpoint of VictoriaMetrics.
	URL string
	// Metrics are the firmware names (without the prefix) of the pushed metrics.
	Metrics []string
	// Interval is the time between two posts. Zero or less is DefaultPushInterval.
	Interval time.Duration
	// Timeout is the time limit of one post. Zero or less is DefaultPushTimeout.
	Timeout time.Duration
	// MaxBytes is the size limit of one batch. The collector drops the samples above the
	// limit. Zero or less is DefaultPushMaxBytes.
	MaxBytes int
}

// pushBuffer is the batch of the pushed samples in the Prometheus text format. The
// collector writes it under c.mu.
type pushBuffer struct {
	metrics  []string
	maxBytes int
	buf      []byte
	samples  int
	dropped  prometheus.Counter
}

// Pusher sends each sample of the selected UDP metrics to an import endpoint, with the
// time of the sample. The scrape path keeps only the last value of each series. The
// firmware can send some metrics at more than 300 samples each second.
//
// A failed post is not sent again: the batch is dropped and counted.
type Pusher struct {
	c        *Collector
	url      string
	interval time.Duration
	timeout  time.Duration
	logger   *slog.Logger
	http     *http.Client

	// The fields below are used only by the goroutine that calls flush.
	spare   []byte
	zw      *gzip.Writer
	failing bool

	samples  prometheus.Counter
	errors   prometheus.Counter
	dropped  prometheus.Counter
	duration prometheus.Histogram
}

// EnablePush makes c write each sample of opts.Metrics to a batch, and returns the
// Pusher that sends the batches. Call Run to start the posts. Call EnablePush before
// the first datagram, and only one time.
func (c *Collector) EnablePush(opts PushOptions, logger *slog.Logger, reg prometheus.Registerer) *Pusher {
	if opts.Interval <= 0 {
		opts.Interval = DefaultPushInterval
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultPushTimeout
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = DefaultPushMaxBytes
	}
	p := &Pusher{
		c:        c,
		url:      opts.URL,
		interval: opts.Interval,
		timeout:  opts.Timeout,
		logger:   logger,
		http:     &http.Client{},
		zw:       gzip.NewWriter(io.Discard),
		samples: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prusa_exporter_udp_push_samples_total",
			Help: "Number of UDP samples that the exporter pushed to the import URL.",
		}),
		errors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prusa_exporter_udp_push_errors_total",
			Help: "Number of failed posts to the import URL. The exporter drops the samples of a failed post.",
		}),
		dropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prusa_exporter_udp_push_dropped_samples_total",
			Help: "Number of UDP samples that the exporter did not push: the batch was full, or the post failed.",
		}),
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "prusa_exporter_udp_push_duration_seconds",
			Help:    "Duration of the posts to the import URL, failed posts included.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		}),
	}
	reg.MustRegister(p.samples, p.errors, p.dropped, p.duration)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.push = &pushBuffer{metrics: slices.Clone(opts.Metrics), maxBytes: opts.MaxBytes, dropped: p.dropped}
	return p
}

// Run posts the batch at each interval until ctx ends. Then it posts the last batch.
// The end of ctx does not stop a post: each post has its own timeout. Else a stop
// during a post loses the samples of that post.
func (p *Pusher) Run(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	postCtx := context.WithoutCancel(ctx)
	for {
		select {
		case <-ctx.Done():
			p.flushAndLog(postCtx)
			return
		case <-ticker.C:
			p.flushAndLog(postCtx)
		}
	}
}

// flushAndLog logs only a change between success and failure. A post fails each
// second while the endpoint is down, and prusa_exporter_udp_push_errors_total counts
// each failure.
func (p *Pusher) flushAndLog(ctx context.Context) {
	err := p.flush(ctx)
	switch {
	case err != nil && !p.failing:
		p.logger.Warn("Cannot push the UDP samples. The exporter drops them until a post succeeds.", logging.ErrorMessage, err)
	case err == nil && p.failing:
		p.logger.Info("The push of the UDP samples works again")
	}
	p.failing = err != nil
}

// flush takes the batch from the collector and posts it. Only one goroutine calls it.
func (p *Pusher) flush(ctx context.Context) error {
	p.c.mu.Lock()
	pb := p.c.push
	batch, n := pb.buf, pb.samples
	pb.buf, pb.samples = p.spare, 0
	p.c.mu.Unlock()
	// The next flush gives this buffer back to the collector, so the two buffers keep
	// their capacity.
	defer func() { p.spare = batch[:0] }()
	if n == 0 {
		return nil
	}
	if err := p.post(ctx, batch); err != nil {
		p.errors.Inc()
		p.dropped.Add(float64(n))
		return err
	}
	p.samples.Add(float64(n))
	return nil
}

func (p *Pusher) post(ctx context.Context, batch []byte) error {
	start := time.Now()
	defer func() { p.duration.Observe(time.Since(start).Seconds()) }()

	// A new buffer for each post: the transport can still read the body of the last
	// request after Do returns, for example after an early 401 or 413 of a proxy.
	// https://github.com/golang/go/blob/go1.27.4/src/net/http/client.go#L574-L576
	zbuf := new(bytes.Buffer)
	p.zw.Reset(zbuf)
	if _, err := p.zw.Write(batch); err != nil {
		return fmt.Errorf("compress the UDP samples: %w", err)
	}
	if err := p.zw.Close(); err != nil {
		return fmt.Errorf("compress the UDP samples: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, zbuf)
	if err != nil {
		return fmt.Errorf("push the UDP samples: %w", err)
	}
	req.Header.Set("Content-Type", "text/plain; version=0.0.4")
	req.Header.Set("Content-Encoding", "gzip")
	res, err := p.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10)) // Read the body, so the connection can be used again.
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("push the UDP samples: %s: %s", res.Status, bytes.TrimSpace(body[:min(len(body), 512)]))
	}
	return nil
}

// pushPoint writes one line for each number field of p to the batch, if the metric is
// in the push list. The labels are in c.labels. The caller holds c.mu.
func (c *Collector) pushPoint(p *point, received time.Time) {
	pb := c.push
	if !slices.Contains(pb.metrics, p.Name) {
		return
	}
	t := p.Time
	if t.IsZero() {
		t = received
	}
	ms := t.UnixMilli()
	for _, f := range p.Fields {
		if f.kind != valueInt && f.kind != valueFloat {
			continue
		}
		c.setName(p.Name, f.key, pushSuffix)
		if !c.validName() {
			continue
		}
		if len(pb.buf) >= pb.maxBytes {
			pb.dropped.Inc()
			continue
		}
		pb.buf = append(pb.buf, c.nameBuf...)
		pb.buf = append(pb.buf, '{')
		for i, l := range c.labels {
			if i > 0 {
				pb.buf = append(pb.buf, ',')
			}
			pb.buf = append(pb.buf, l.key...)
			pb.buf = append(pb.buf, '=', '"')
			pb.buf = appendLabelValue(pb.buf, l.value)
			pb.buf = append(pb.buf, '"')
		}
		pb.buf = append(pb.buf, '}', ' ')
		pb.buf = strconv.AppendFloat(pb.buf, f.num, 'g', -1, 64)
		pb.buf = append(pb.buf, ' ')
		pb.buf = strconv.AppendInt(pb.buf, ms, 10)
		pb.buf = append(pb.buf, '\n')
		pb.samples++
	}
}

// appendLabelValue appends v with the escapes of the Prometheus text format: backslash,
// double quote and line feed. expfmt has this code, but only for its own types, which
// allocate for each sample.
func appendLabelValue(b []byte, v string) []byte {
	for i := range len(v) {
		switch c := v[i]; c {
		case '\\':
			b = append(b, '\\', '\\')
		case '"':
			b = append(b, '\\', '"')
		case '\n':
			b = append(b, '\\', 'n')
		default:
			b = append(b, c)
		}
	}
	return b
}
