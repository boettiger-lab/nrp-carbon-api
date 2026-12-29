// Package fleet measures the energy, carbon and speed of every LLM replica on
// NRP and groups them by model, then by site and hardware.
//
// It keeps one record per replica per 5 minutes for the last 7 days (what
// NRP's Prometheus retains), filled from Prometheus at start and extended
// every 5 minutes. Cards, windows and charts are all sums over those records,
// so visitors never cause a Prometheus query.
package fleet

import (
	"fmt"
	"log"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/boettiger-lab/carbon-api/internal/grid"
	"github.com/boettiger-lab/carbon-api/internal/prom"
)

const (
	Step      = 5 * time.Minute
	Retention = 7 * 24 * time.Hour
	stepSec   = 300.0
	selector  = `namespace=~"nrp-llm|sdsc-llm"`
)

// Prom is the part of the Prometheus client the store uses.
type Prom interface {
	Query(string) ([]prom.Result, error)
	RangeQuery(string, time.Time, time.Time, time.Duration) ([]prom.RangeSeries, error)
}

// Cell is one replica over one 5-minute step.
type Cell struct {
	Up      bool    // vLLM was exporting metrics
	Metered bool    // DCGM reported this replica's GPU power
	Watts   float64 // every GPU of the replica, worker pods included
	GPUs    float64
	Util    float64 // mean GPU utilisation, %
	Prompt  float64 // tokens, cached ones included
	Cached  float64 // prompt tokens read from the prefix cache
	Gen     float64
	DecodeS float64 // seconds of decoding, added up over requests
	Busy    float64 // share of the step with any request running
	Waiting float64
	Reqs    float64
	HasKV   bool
	KV      float64 // peak share of the KV cache in use, %
	Drafted float64 // speculative tokens proposed, and those kept
	Accepts float64
	Preempt float64 // running requests evicted to free KV cache
}

// replica identifies a pod on a node: a StatefulSet pod keeps its name when it
// moves, and its power then belongs to another site.
type replica struct{ ns, pod, node string }

type podID struct{ ns, pod string }

type podInfo struct{ model, container, gpu, node string }

type nodeInfo struct{ zone, gpu string }

type Store struct {
	p Prom

	mu       sync.RWMutex
	cells    map[replica]map[int64]*Cell
	live     map[replica]*Cell
	liveAt   time.Time
	other    float64 // W in the LLM namespaces that belong to no vLLM model
	pods     map[podID]podInfo
	reqGPU   map[podID]nodeGPU
	nodes    map[string]nodeInfo
	lat      map[string]map[string]map[string]float64 // window, latency, model
	lastStep int64
	now      func() time.Time
}

type nodeGPU struct {
	name  string
	count float64
}

func New(p Prom) *Store {
	return &Store{p: p, cells: map[replica]map[int64]*Cell{}, live: map[replica]*Cell{}, pods: map[podID]podInfo{},
		reqGPU: map[podID]nodeGPU{}, nodes: map[string]nodeInfo{}, lat: map[string]map[string]map[string]float64{}, now: time.Now}
}

// once averages the copies of a series that differ only in how it was scraped:
// a pod matched by two Services is scraped twice, and a sum would double it.
func once(expr string) string {
	return `avg without (job, service, endpoint, instance) (` + expr + `)`
}

func byPod(expr string, extra string) string {
	return fmt.Sprintf(`sum by (namespace, pod%s) (%s)`, extra, once(expr))
}

func rate(counter string) string {
	return byPod(fmt.Sprintf(`increase(%s{%s}[5m])`, counter, selector), "")
}

// queries are evaluated at each step's end and cover the 5 minutes before it.
func queries() map[string]string {
	const power = `DCGM_FI_DEV_POWER_USAGE{` + selector + `}`
	const gpuBy = `namespace, pod, container, Hostname, modelName`
	running := byPod(`vllm:num_requests_running{`+selector+`}`, "")
	return map[string]string{
		"watts":   `sum by (` + gpuBy + `) (avg_over_time(` + power + `[5m]))`,
		"gpus":    `count by (` + gpuBy + `) (` + power + `)`,
		"util":    `avg by (namespace, pod) (avg_over_time(DCGM_FI_DEV_GPU_UTIL{` + selector + `}[5m]))`,
		"up":      byPod(`vllm:num_requests_running{`+selector+`}`, ", container, model_name"),
		"node":    `max by (namespace, pod, node) (kube_pod_info{` + selector + `})`,
		"busy":    `avg_over_time((` + running + ` > bool 0)[5m:30s])`,
		"waiting": byPod(`avg_over_time(vllm:num_requests_waiting{`+selector+`}[5m])`, ""),
		"prompt":  rate("vllm:prompt_tokens_total"),
		"cached":  rate("vllm:prompt_tokens_cached_total"),
		"gen":     rate("vllm:generation_tokens_total"),
		"decode":  rate("vllm:inter_token_latency_seconds_sum"),
		"reqs":    rate("vllm:request_success_total"),
		"kv":      byPod(`max_over_time(vllm:kv_cache_usage_perc{`+selector+`}[5m])`, "") + ` * 100`,
		"drafted": rate("vllm:spec_decode_num_draft_tokens_total"),
		"accepts": rate("vllm:spec_decode_num_accepted_tokens_total"),
		"preempt": rate("vllm:num_preemptions_total"),
	}
}

// workerRe matches the second pod of a replica split over two nodes. It
// exports no model name; its leader is the -inference- pod of the same number.
var workerRe = regexp.MustCompile(`-worker-(\d+)$`)

func leaderOf(pod string) (string, bool) {
	if !workerRe.MatchString(pod) {
		return "", false
	}
	return workerRe.ReplaceAllString(pod, "-inference-$1"), true
}

// fetch runs every query over [start, end]; nil and an error if any fails, so
// a step is never stored with one metric missing.
func (s *Store) fetch(start, end time.Time) (map[string][]prom.RangeSeries, error) {
	type res struct {
		name string
		s    []prom.RangeSeries
		err  error
	}
	qs := queries()
	ch, sem := make(chan res, len(qs)), make(chan struct{}, 3)
	for name, q := range qs {
		go func(name, q string) {
			sem <- struct{}{}
			defer func() { <-sem }()
			r, err := s.complete(q, start, end)
			ch <- res{name, r, err}
		}(name, q)
	}
	out := map[string][]prom.RangeSeries{}
	var first error
	for range qs {
		r := <-ch
		if r.err != nil && first == nil {
			first = fmt.Errorf("%s: %w", r.name, r.err)
		}
		out[r.name] = r.s
	}
	if first != nil {
		return nil, first
	}
	return out, nil
}

// NRP's address is a load balancer over two Prometheus servers, each with holes
// (hours long, at different times) that the other can fill. Nothing in an
// answer says which server gave it.
const maxAttempts = 8

// complete repeats a query until the answers together cover every step.
func (s *Store) complete(q string, start, end time.Time) ([]prom.RangeSeries, error) {
	type cell struct {
		v    float64
		edge bool
	}
	merged, labels := map[string]map[int64]cell{}, map[string]map[string]string{}
	covered := map[int64]bool{} // steps with a value not beside a hole
	step := int64(stepSec)
	want := int((end.Unix()-start.Unix())/step) + 1
	var err error
	answered := false
	for try := 0; try < maxAttempts && len(covered) < want; try++ {
		var r []prom.RangeSeries
		if r, err = s.p.RangeQuery(q, start, end, Step); err != nil {
			continue
		}
		answered = true
		have := map[int64]bool{}
		for _, sr := range r {
			for _, pt := range sr.Points {
				have[pt.Time.Unix()] = true
			}
		}
		// Beside a hole a 5-minute rate has only part of its samples.
		edge := func(ts int64) bool {
			return ts > start.Unix() && !have[ts-step] || ts < end.Unix() && !have[ts+step]
		}
		for ts := range have {
			if !edge(ts) {
				covered[ts] = true
			}
		}
		for _, sr := range r {
			k := labelKey(sr.Metric)
			if merged[k] == nil {
				merged[k], labels[k] = map[int64]cell{}, sr.Metric
			}
			for _, pt := range sr.Points {
				ts := pt.Time.Unix()
				if old, ok := merged[k][ts]; !ok || old.edge && !edge(ts) {
					merged[k][ts] = cell{pt.Value, edge(ts)}
				}
			}
		}
	}
	if !answered {
		return nil, err
	}
	out := make([]prom.RangeSeries, 0, len(merged))
	for k, m := range merged {
		sr := prom.RangeSeries{Metric: labels[k]}
		for ts, c := range m {
			sr.Points = append(sr.Points, prom.RangePoint{Time: time.Unix(ts, 0), Value: c.v})
		}
		sort.Slice(sr.Points, func(i, j int) bool { return sr.Points[i].Time.Before(sr.Points[j].Time) })
		out = append(out, sr)
	}
	return out, nil
}

func labelKey(m map[string]string) string {
	ks := make([]string, 0, len(m))
	for k, v := range m {
		ks = append(ks, k+"="+v)
	}
	sort.Strings(ks)
	return strings.Join(ks, "\x00")
}

// needed are the queries a step must have an answer to, from any pod at all:
// without one of them its tokens and its energy would not belong together.
var needed = []string{"up", "watts", "prompt", "cached", "gen", "decode"}

// dropPartial removes the steps no server has whole.
func dropPartial(t table, r map[string][]prom.RangeSeries) {
	n := map[int64]int{}
	for _, name := range needed {
		seen := map[int64]bool{}
		for _, sr := range r[name] {
			for _, pt := range sr.Points {
				seen[pt.Time.Unix()] = true
			}
		}
		for ts := range seen {
			n[ts]++
		}
	}
	for k, m := range t {
		for ts := range m {
			if n[ts] < len(needed) {
				delete(m, ts)
			}
		}
		if len(m) == 0 {
			delete(t, k)
		}
	}
}

type table map[replica]map[int64]*Cell

func (t table) at(k replica, ts int64) *Cell {
	if t[k] == nil {
		t[k] = map[int64]*Cell{}
	}
	if t[k][ts] == nil {
		t[k][ts] = &Cell{}
	}
	return t[k][ts]
}

// build joins the query results into cells. known supplies the model of a pod
// that draws power before its server is up. It returns the pods it learned and
// the watts per step that belong to no model.
func build(r map[string][]prom.RangeSeries, known map[podID]podInfo) (table, map[podID]podInfo, map[int64]float64) {
	t, pods, other := table{}, map[podID]podInfo{}, map[int64]float64{}
	for k, v := range known {
		pods[k] = v
	}
	id := func(m map[string]string) podID { return podID{m["namespace"], m["pod"]} }

	// Where each pod was at each step. DCGM's Hostname is the node.
	where := map[podID]map[int64]string{}
	for _, name := range []string{"node", "watts"} {
		for _, sr := range r[name] {
			node := sr.Metric["node"]
			if node == "" {
				node = sr.Metric["Hostname"]
			}
			if node == "" {
				continue
			}
			p := id(sr.Metric)
			if where[p] == nil {
				where[p] = map[int64]string{}
			}
			for _, pt := range sr.Points {
				where[p][pt.Time.Unix()] = node
			}
		}
	}
	// NRP's telemetry has gaps in which a pod still serves but nothing says
	// where: it is where it last was, or, at the start of a batch, will be.
	locate := func(p podID, ts int64) string {
		if n := where[p][ts]; n != "" {
			return n
		}
		best, node := int64(math.MaxInt64), known[p].node
		for t, n := range where[p] {
			d := ts - t
			if d < 0 {
				d = -d * 1000 // an earlier sighting wins over a later one
			}
			if d < best {
				best, node = d, n
			}
		}
		return node
	}
	latest := map[podID]int64{}
	for _, sr := range r["up"] {
		p := id(sr.Metric)
		if len(sr.Points) == 0 || sr.Metric["model_name"] == "" {
			continue
		}
		if last := sr.Points[len(sr.Points)-1].Time.Unix(); last >= latest[p] {
			latest[p] = last
			info := pods[p]
			info.model, info.container, info.node = sr.Metric["model_name"], sr.Metric["container"], locate(p, last)
			pods[p] = info
		}
		for _, pt := range sr.Points {
			ts := pt.Time.Unix()
			t.at(replica{p.ns, p.pod, locate(p, ts)}, ts).Up = true
		}
	}

	// GPU power and count, a worker's added to its leader.
	for _, name := range []string{"watts", "gpus"} {
		for _, sr := range r[name] {
			p := id(sr.Metric)
			owner := p
			if l, ok := leaderOf(p.pod); ok {
				owner = podID{p.ns, l}
			}
			info, isModel := pods[owner]
			isModel = isModel && info.model != ""
			if isModel && owner == p && sr.Metric["modelName"] != "" {
				info.gpu = sr.Metric["modelName"]
				pods[owner] = info
			}
			for _, pt := range sr.Points {
				ts := pt.Time.Unix()
				if !isModel {
					if name == "watts" {
						other[ts] += pt.Value
					}
					continue
				}
				node := locate(owner, ts)
				if node == "" {
					node = sr.Metric["Hostname"]
				}
				c := t.at(replica{owner.ns, owner.pod, node}, ts)
				if name == "watts" {
					c.Watts += pt.Value
					c.Metered = true
				} else {
					c.GPUs += pt.Value
				}
			}
		}
	}

	set := map[string]func(*Cell, float64){
		"util": func(c *Cell, v float64) { c.Util = v }, "busy": func(c *Cell, v float64) { c.Busy = v },
		"waiting": func(c *Cell, v float64) { c.Waiting = v }, "prompt": func(c *Cell, v float64) { c.Prompt = v },
		"cached": func(c *Cell, v float64) { c.Cached = v }, "gen": func(c *Cell, v float64) { c.Gen = v },
		"decode": func(c *Cell, v float64) { c.DecodeS = v }, "reqs": func(c *Cell, v float64) { c.Reqs = v },
		"kv":      func(c *Cell, v float64) { c.KV, c.HasKV = v, true },
		"drafted": func(c *Cell, v float64) { c.Drafted = v }, "accepts": func(c *Cell, v float64) { c.Accepts = v },
		"preempt": func(c *Cell, v float64) { c.Preempt = v },
	}
	for name, f := range set {
		for _, sr := range r[name] {
			p := id(sr.Metric)
			if pods[p].model == "" {
				continue
			}
			for _, pt := range sr.Points {
				ts := pt.Time.Unix()
				k := replica{p.ns, p.pod, locate(p, ts)}
				// Only onto a step the pod is known in: a rate outlives its pod
				// by up to 5 minutes and would make a replica with no site.
				if t[k] != nil && t[k][ts] != nil {
					f(t[k][ts], pt.Value)
				}
			}
		}
	}
	dropPartial(t, r)
	return t, pods, other
}

// refreshNodes reads each node's site and GPU, and the GPUs each pod asked for
// (the only record of a GPU DCGM does not watch).
func (s *Store) refreshNodes() error {
	res, err := s.p.Query(`max by (node, label_topology_kubernetes_io_zone, label_nvidia_com_gpu_product) (kube_node_labels)`)
	if err != nil {
		return err
	}
	nodes := map[string]nodeInfo{}
	for _, r := range res {
		nodes[r.Metric["node"]] = nodeInfo{r.Metric["label_topology_kubernetes_io_zone"], strings.ReplaceAll(r.Metric["label_nvidia_com_gpu_product"], "-", " ")}
	}
	req, err := s.p.Query(`sum by (namespace, pod, resource) (kube_pod_container_resource_requests{` + selector + `, resource=~"nvidia_com_.*"})`)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodes = nodes
	for _, r := range req {
		s.reqGPU[podID{r.Metric["namespace"], r.Metric["pod"]}] = nodeGPU{r.Metric["resource"], r.Value}
	}
	return nil
}

// ingest stores the steps in (start, end].
func (s *Store) ingest(start, end time.Time) error {
	r, err := s.fetch(start, end)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, pods, _ := build(r, s.pods)
	s.pods = pods
	for k, m := range t {
		if s.cells[k] == nil {
			s.cells[k] = map[int64]*Cell{}
		}
		for ts, c := range m {
			s.cells[k][ts] = c
		}
	}
	s.lastStep = max(s.lastStep, end.Unix())
	cut := s.now().Add(-Retention).Unix()
	for k, m := range s.cells {
		for ts := range m {
			if ts < cut {
				delete(m, ts)
			}
		}
		if len(m) == 0 {
			delete(s.cells, k)
		}
	}
	return nil
}

func (s *Store) refreshLive() error {
	now := s.now()
	r, err := s.fetch(now, now)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, pods, other := build(r, s.pods)
	if len(t) == 0 {
		return fmt.Errorf("no server has every metric at %s", now.UTC().Format(time.RFC3339))
	}
	s.pods = pods
	s.live = map[replica]*Cell{}
	for k, m := range t {
		for _, c := range m {
			s.live[k] = c
		}
	}
	s.other = 0
	for _, w := range other {
		s.other += w
	}
	s.liveAt = now
	return nil
}

// latencies are the per-model quantiles the cards show.
var latencies = map[string]struct {
	hist string
	q    float64
}{
	"ttft50":  {"vllm:time_to_first_token_seconds", 0.5},
	"e2e50":   {"vllm:e2e_request_latency_seconds", 0.5},
	"e2e95":   {"vllm:e2e_request_latency_seconds", 0.95},
	"queue95": {"vllm:request_queue_time_seconds", 0.95},
}

// minTail is the fewest requests a 95th percentile is given for.
const minTail = 20

func latencyQuery(hist string, q float64, w string) string {
	sel := `{` + selector + `}[` + w + `]`
	expr := fmt.Sprintf(`histogram_quantile(%g, sum by (le, model_name) (`, q) + once(`rate(`+hist+`_bucket`+sel+`)`) + `))`
	if q > 0.5 {
		expr += fmt.Sprintf(` and on (model_name) (sum by (model_name) (%s) >= %d)`, once(`increase(`+hist+`_count`+sel+`)`), minTail)
	}
	return expr
}

// refreshLatency computes each model's latency quantiles over w.
func (s *Store) refreshLatency(w string) error {
	var first error
	for name, l := range latencies {
		res, err := s.p.Query(latencyQuery(l.hist, l.q, w))
		if err != nil {
			if first == nil {
				first = fmt.Errorf("%s: %w", name, err)
			}
			continue
		}
		m := map[string]float64{}
		for _, r := range res {
			if !math.IsNaN(r.Value) && !math.IsInf(r.Value, 0) {
				m[r.Metric["model_name"]] = r.Value
			}
		}
		s.mu.Lock()
		if s.lat[w] == nil {
			s.lat[w] = map[string]map[string]float64{}
		}
		s.lat[w][name] = m
		s.mu.Unlock()
	}
	return first
}

func lastFullStep(now time.Time) time.Time { return now.Add(-time.Minute).Truncate(Step) }

// Run fills the store and keeps it current. Call in a goroutine.
func (s *Store) Run() {
	try := func(what string, err error) bool {
		if err != nil {
			log.Printf("fleet: %s: %v", what, err)
		}
		return err == nil
	}
	for !try("nodes", s.refreshNodes()) {
		time.Sleep(15 * time.Second)
	}
	try("live", s.refreshLive())
	// Newest day first, so the 24 h window is right within seconds.
	end := lastFullStep(s.now())
	pending := [][2]time.Time{}
	for d := 0; d < 7; d++ {
		e := end.Add(-time.Duration(d) * 24 * time.Hour)
		pending = append(pending, [2]time.Time{e.Add(-24*time.Hour + Step), e})
	}
	var failed [][2]time.Time
	for _, p := range pending {
		if !try("backfill", s.ingest(p[0], p[1])) {
			failed = append(failed, p)
		}
	}
	log.Printf("fleet: backfilled %d of 7 days", 7-len(failed))
	for _, w := range []string{"15m", "24h", "7d"} {
		try("latency", s.refreshLatency(w))
	}
	for i := 1; ; i++ {
		time.Sleep(time.Minute)
		try("live", s.refreshLive())
		s.mu.RLock()
		last := time.Unix(s.lastStep, 0)
		s.mu.RUnlock()
		if oldest := s.now().Add(-24 * time.Hour).Truncate(Step); last.Before(oldest) {
			last = oldest
		}
		if e := lastFullStep(s.now()); e.After(last) {
			try("steps", s.ingest(last.Add(Step), e))
			try("latency", s.refreshLatency("15m"))
			if len(failed) > 0 && try("backfill", s.ingest(failed[0][0], failed[0][1])) {
				failed = failed[1:]
			}
		}
		if i%60 == 0 {
			try("nodes", s.refreshNodes())
			try("latency", s.refreshLatency("24h"))
			try("latency", s.refreshLatency("7d"))
		}
	}
}

// site is the grid behind a node.
func (s *Store) site(node string) grid.Site { return grid.Lookup(s.nodes[node].zone) }
