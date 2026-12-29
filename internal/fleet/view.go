package fleet

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/boettiger-lab/carbon-api/internal/grid"
)

// Stats describes one model, or one of its sites, over a period.
//
// Per-token figures divide the energy of the METERED steps by the tokens of
// those same steps, so a replica whose GPU reports no power neither adds
// tokens for free nor lowers the figure.
type Stats struct {
	PowerWatts   *float64 `json:"power_watts,omitempty"` // mean while serving, every replica together
	EnergyKWh    *float64 `json:"energy_kwh,omitempty"`
	CO2Grams     *float64 `json:"co2_grams,omitempty"`
	CO2PerHour   *float64 `json:"co2_grams_per_hour,omitempty"`
	JPer1K       *float64 `json:"joules_per_1k_tokens,omitempty"`
	CO2Per1K     *float64 `json:"co2_mg_per_1k_tokens,omitempty"`
	JPer1KNew    *float64 `json:"joules_per_1k_uncached_tokens,omitempty"`
	CO2Per1KNew  *float64 `json:"co2_mg_per_1k_uncached_tokens,omitempty"`
	PromptTokens float64  `json:"prompt_tokens"`
	GenTokens    float64  `json:"generation_tokens"`
	Requests     float64  `json:"requests"`
	MeteredReqs  float64  `json:"metered_requests"` // those behind energy_kwh
	CachedPct    *float64 `json:"cached_prompt_percent,omitempty"`
	UtilPct      *float64 `json:"gpu_util_percent,omitempty"`
	PromptPerSec float64  `json:"prompt_tokens_per_sec"`
	GenPerSec    float64  `json:"generation_tokens_per_sec"`
	// Decode = PerRequest × Running, exactly, as rounded.
	Decode     *float64 `json:"decode_tokens_per_sec,omitempty"`
	PerRequest *float64 `json:"decode_tokens_per_sec_per_request,omitempty"`
	Running    *float64 `json:"requests_generating,omitempty"`
	Waiting    float64  `json:"requests_waiting"`
	TTFT       *float64 `json:"ttft_p50_seconds,omitempty"`
	E2E50      *float64 `json:"e2e_p50_seconds,omitempty"`
	E2E95      *float64 `json:"e2e_p95_seconds,omitempty"`
	Queue95    *float64 `json:"queue_p95_seconds,omitempty"`
	// KV cache: each replica's 5-minute peak, averaged, and the highest of them.
	KVMean     *float64 `json:"kv_cache_percent,omitempty"`
	KVPeak     *float64 `json:"kv_cache_peak_percent,omitempty"`
	SpecAccept *float64 `json:"spec_decode_accept_percent,omitempty"` // absent without speculative decoding
	Preempted  float64  `json:"preemptions"`
	Hours      float64  `json:"replica_hours"`
	MeteredPct float64  `json:"metered_percent"` // share of tokens with a power reading
}

// Deployment is a model on one kind of hardware at one site.
type Deployment struct {
	ID           string            `json:"id"`
	Site         grid.Site         `json:"site"`
	GPU          string            `json:"gpu_hardware"`
	GPUsPer      int               `json:"gpus_per_replica"`
	Replicas     int               `json:"replicas"` // serving now
	Nodes        []string          `json:"nodes"`
	Status       string            `json:"status"`
	PowerMetered bool              `json:"power_metered"`
	Live         *Stats            `json:"live,omitempty"`
	Windows      map[string]*Stats `json:"windows"`
}

type Availability struct {
	Start       int64 `json:"start"`
	StepSeconds int64 `json:"step_seconds"`
	States      []int `json:"states"` // 0 not serving, 1 serving idle, 2 active
}

type Model struct {
	ID           string                   `json:"id"`
	Name         string                   `json:"model_name"`
	Status       string                   `json:"status"`
	LastSeen     time.Time                `json:"last_seen"`
	Live         *Stats                   `json:"live,omitempty"`
	Windows      map[string]*Stats        `json:"windows"`
	Availability map[string]*Availability `json:"availability"`
	Deployments  []*Deployment            `json:"deployments"`
}

type Snapshot struct {
	Models     []*Model  `json:"models"`
	Windows    []string  `json:"windows"`
	DataStart  time.Time `json:"data_start"`
	UpdatedAt  time.Time `json:"updated_at"`
	OtherWatts float64   `json:"other_gpu_watts"`
	USAverage  float64   `json:"us_average_kg_per_kwh"`
}

var Windows = map[string]time.Duration{"24h": 24 * time.Hour, "7d": Retention}

func round(v float64, d int) float64 { p := math.Pow(10, float64(d)); return math.Round(v*p) / p }

// sig keeps n significant digits: per-token figures span four decades.
func sig(v float64, n int) float64 {
	if v == 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return round(v, n-1-int(math.Floor(math.Log10(math.Abs(v)))))
}
func ref(v float64) *float64 { return &v }

// sum accumulates cells. seconds is the length each cell stands for.
type sum struct {
	joules, grams               float64
	prompt, cached, gen, reqs   float64
	mReqs                       float64
	mTokens, mNew               float64 // tokens, and uncached tokens, of metered steps
	decodeS, waiting            float64
	utilSum, utilN, secs, mSecs float64
	kvSum, kvN, kvPeak          float64
	drafted, accepts, preempt   float64
	perReplica                  map[replica]*[2]float64
	metered                     map[int64]bool // steps with a power reading
	first, last                 int64
}

func (a *sum) add(k replica, ts int64, c *Cell, intensity float64) {
	if a.perReplica == nil {
		a.perReplica = map[replica]*[2]float64{}
	}
	a.prompt, a.cached, a.gen, a.reqs = a.prompt+c.Prompt, a.cached+c.Cached, a.gen+c.Gen, a.reqs+c.Reqs
	a.decodeS += c.DecodeS
	a.waiting += c.Waiting
	a.drafted, a.accepts, a.preempt = a.drafted+c.Drafted, a.accepts+c.Accepts, a.preempt+c.Preempt
	if c.HasKV {
		a.kvSum, a.kvN, a.kvPeak = a.kvSum+c.KV, a.kvN+1, math.Max(a.kvPeak, c.KV)
	}
	if c.Metered {
		j := c.Watts * stepSec
		a.joules, a.grams, a.mSecs = a.joules+j, a.grams+j/3.6e6*intensity*1000, a.mSecs+stepSec
		a.mTokens += c.Prompt + c.Gen
		a.mReqs += c.Reqs
		a.mNew += math.Max(0, c.Prompt-c.Cached) + c.Gen
		if a.metered == nil {
			a.metered = map[int64]bool{}
		}
		a.metered[ts] = true
		a.utilSum, a.utilN = a.utilSum+c.Util*c.GPUs, a.utilN+c.GPUs
	}
	if c.Up {
		a.secs += stepSec
	}
	r := a.perReplica[k]
	if r == nil {
		r = &[2]float64{}
		a.perReplica[k] = r
	}
	r[0], r[1] = r[0]+c.DecodeS, r[1]+c.Busy*stepSec
	if a.first == 0 || ts < a.first {
		a.first = ts
	}
	a.last = max(a.last, ts)
}

// minRate, tok/s: below it, power over tokens only says the GPUs were idle.
const minRate = 5

// stats turns the sums into figures. span is the wall-clock length in seconds
// that rates and mean power are taken over.
func (a *sum) stats(span float64, live bool) *Stats {
	st := &Stats{PromptTokens: math.Round(a.prompt), GenTokens: math.Round(a.gen), Requests: math.Round(a.reqs), MeteredReqs: math.Round(a.mReqs),
		PromptPerSec: round(a.prompt/span, 1), GenPerSec: round(a.gen/span, 1), Hours: round(a.secs/3600, 1), Preempted: math.Round(a.preempt)}
	if a.kvN > 0 {
		st.KVMean, st.KVPeak = ref(round(a.kvSum/a.kvN, 1)), ref(round(a.kvPeak, 1))
	}
	if a.drafted > 0 {
		st.SpecAccept = ref(round(math.Min(100, 100*a.accepts/a.drafted), 1))
	}
	if live {
		st.Waiting = math.Round(a.waiting)
	}
	if a.mSecs > 0 {
		// Over the steps with a reading, so a telemetry gap is not 0 W.
		on := float64(len(a.metered)) * stepSec
		st.PowerWatts = ref(round(a.joules/on, 1))
		st.EnergyKWh, st.CO2Grams = ref(sig(a.joules/3.6e6, 5)), ref(sig(a.grams, 5))
		st.CO2PerHour = ref(round(a.grams/on*3600, 1))
		if a.mTokens >= minRate*on {
			st.JPer1K, st.CO2Per1K = ref(sig(a.joules/a.mTokens*1000, 4)), ref(sig(a.grams/a.mTokens*1e6, 4))
		}
		if a.mTokens >= minRate*on && a.mNew > 0 {
			st.JPer1KNew, st.CO2Per1KNew = ref(sig(a.joules/a.mNew*1000, 4)), ref(sig(a.grams/a.mNew*1e6, 4))
		}
	}
	if a.prompt > 0 {
		st.CachedPct = ref(round(math.Min(100, 100*a.cached/a.prompt), 1))
	}
	if a.utilN > 0 {
		st.UtilPct = ref(round(a.utilSum/a.utilN, 1))
	}
	if t := a.prompt + a.gen; t > 0 {
		st.MeteredPct = round(100*a.mTokens/t, 1)
	}
	if a.decodeS > 0 && a.gen > 0 {
		per := round(a.gen/a.decodeS, 1)
		st.PerRequest = &per
		if live {
			var run float64
			for _, r := range a.perReplica {
				if r[1] > 0 {
					run += r[0] / r[1]
				}
			}
			run = math.Max(0.1, round(run, 1))
			st.Running, st.Decode = &run, ref(round(per*run, 1))
		}
	}
	return st
}

type groupKey struct {
	model, zone, gpu string
	per              int
}

func gpuName(s string) string {
	// DCGM and the node labels spell the same GPU with and without dashes.
	s = strings.TrimPrefix(strings.ReplaceAll(s, "-", " "), "NVIDIA ")
	for _, x := range []string{" HBM3", " Generation"} {
		s = strings.TrimSuffix(s, x)
	}
	return s
}

// key places a replica: its model, site and hardware.
func (s *Store) key(k replica) groupKey {
	id := podID{k.ns, k.pod}
	info := s.pods[id]
	gpu := info.gpu
	if gpu == "" || info.node != k.node && s.nodes[k.node].gpu != "" {
		gpu = s.nodes[k.node].gpu
	}
	per := 0.0
	for _, m := range []map[int64]*Cell{s.cells[k], {0: s.liveCell(k)}} {
		for _, c := range m {
			per = math.Max(per, c.GPUs)
		}
	}
	if per == 0 {
		per = s.reqGPU[id].count
	}
	if gpu == "" {
		gpu = "GPU type not reported"
	}
	return groupKey{info.model, s.nodes[k.node].zone, gpuName(gpu), int(per)}
}

func (s *Store) liveCell(k replica) *Cell {
	if c := s.live[k]; c != nil {
		return c
	}
	return &Cell{}
}

func status(c *Cell) int {
	switch {
	case c.Prompt+c.Gen > 0:
		return 2
	case c.Up:
		return 1
	}
	return 0
}

var statusName = [...]string{"offline", "idle", "generating"}

const stripCells = 48

// Snapshot computes everything the cards show.
func (s *Store) Snapshot() *Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.now()
	out := &Snapshot{Models: []*Model{}, Windows: []string{"24h", "7d"}, UpdatedAt: s.liveAt, OtherWatts: round(s.other, 0), USAverage: grid.USAverage}

	keys := map[replica]groupKey{}
	for k := range s.cells {
		keys[k] = s.key(k)
	}
	for k := range s.live {
		keys[k] = s.key(k)
	}
	type acc struct {
		live sum
		win  map[string]*sum
		up   int
		st   int
	}
	fresh := func() *acc { return &acc{win: map[string]*sum{"24h": {}, "7d": {}}} }
	models, deps := map[string]*acc{}, map[groupKey]*acc{}
	strips := map[string]map[string]*Availability{}
	nodes := map[groupKey]map[string]bool{}
	lastSeen := map[string]int64{}
	oldest := now.Unix()
	for k, g := range keys {
		if g.model == "" {
			continue
		}
		if models[g.model] == nil {
			models[g.model] = fresh()
			strips[g.model] = map[string]*Availability{}
			for w, d := range Windows {
				strips[g.model][w] = &Availability{Start: now.Add(-d).Unix(), StepSeconds: int64(d.Seconds()) / stripCells, States: make([]int, stripCells)}
			}
		}
		if deps[g] == nil {
			deps[g], nodes[g] = fresh(), map[string]bool{}
		}
		in := s.site(k.node).Intensity
		for ts, c := range s.cells[k] {
			oldest = min(oldest, ts)
			for w, d := range Windows {
				if ts <= now.Add(-d).Unix() {
					continue
				}
				models[g.model].win[w].add(k, ts, c, in)
				deps[g].win[w].add(k, ts, c, in)
				a := strips[g.model][w]
				if i := int((ts - a.Start) / a.StepSeconds); i >= 0 && i < stripCells {
					a.States[i] = max(a.States[i], status(c))
				}
			}
			if c.Up {
				lastSeen[g.model] = max(lastSeen[g.model], ts)
			}
		}
		if c := s.live[k]; c != nil {
			models[g.model].live.add(k, s.liveAt.Unix(), c, in)
			deps[g].live.add(k, s.liveAt.Unix(), c, in)
			if c.Up {
				models[g.model].up++
				deps[g].up++
				nodes[g][k.node] = true
				lastSeen[g.model] = s.liveAt.Unix()
			}
			models[g.model].st = max(models[g.model].st, status(c)*b2i(c.Up))
			deps[g].st = max(deps[g].st, status(c)*b2i(c.Up))
		}
	}
	fill := func(a *acc) (*Stats, map[string]*Stats) {
		var live *Stats
		if a.up > 0 {
			live = a.live.stats(stepSec, true)
		}
		wins := map[string]*Stats{}
		for w, x := range a.win {
			if len(x.perReplica) > 0 && x.secs > 0 {
				// Rates over the part of the window with data, first step to last.
				wins[w] = x.stats(float64(x.last-x.first)+stepSec, false)
			}
		}
		return live, wins
	}
	byModel := map[string]*Model{}
	for name, a := range models {
		m := &Model{ID: name, Name: name, Status: statusName[a.st], LastSeen: time.Unix(lastSeen[name], 0).UTC(), Availability: strips[name], Deployments: []*Deployment{}}
		m.Live, m.Windows = fill(a)
		s.setLatency(m.Live, "15m", name)
		for w, st := range m.Windows {
			s.setLatency(st, w, name)
		}
		if len(m.Windows) == 0 && m.Live == nil {
			continue
		}
		byModel[name] = m
		out.Models = append(out.Models, m)
	}
	for g, a := range deps {
		m := byModel[g.model]
		if m == nil {
			continue
		}
		d := &Deployment{ID: depID(g), Site: grid.Lookup(g.zone), GPU: g.gpu, GPUsPer: g.per, Replicas: a.up, Status: statusName[a.st], Nodes: []string{}}
		d.Live, d.Windows = fill(a)
		if d.Live == nil && len(d.Windows) == 0 {
			continue
		}
		for n := range nodes[g] {
			d.Nodes = append(d.Nodes, n)
		}
		sort.Strings(d.Nodes)
		d.PowerMetered = d.Live != nil && d.Live.PowerWatts != nil
		for _, st := range d.Windows {
			d.PowerMetered = d.PowerMetered || st.PowerWatts != nil
		}
		m.Deployments = append(m.Deployments, d)
	}
	for _, m := range out.Models {
		sort.Slice(m.Deployments, func(i, j int) bool {
			a, b := m.Deployments[i], m.Deployments[j]
			if (a.Replicas > 0) != (b.Replicas > 0) {
				return a.Replicas > 0
			}
			if a.Site.Intensity != b.Site.Intensity {
				return a.Site.Intensity < b.Site.Intensity
			}
			return a.ID < b.ID
		})
	}
	// Online first, then by name: a fixed order, so cards do not move.
	sort.Slice(out.Models, func(i, j int) bool {
		a, b := out.Models[i], out.Models[j]
		if (a.Status != "offline") != (b.Status != "offline") {
			return a.Status != "offline"
		}
		return short(a.Name) < short(b.Name)
	})
	out.DataStart = time.Unix(oldest, 0).UTC()
	return out
}

func (s *Store) setLatency(st *Stats, w, model string) {
	if st == nil {
		return
	}
	for name, p := range map[string]**float64{"ttft50": &st.TTFT, "e2e50": &st.E2E50, "e2e95": &st.E2E95, "queue95": &st.Queue95} {
		if v, ok := s.lat[w][name][model]; ok {
			*p = ref(round(v, 3))
		}
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
func short(n string) string { return strings.ToLower(n[strings.LastIndex(n, "/")+1:]) }
func depID(g groupKey) string {
	return strings.NewReplacer(" ", "-").Replace(g.zone + "/" + strconv.Itoa(g.per) + "x" + g.gpu)
}

// Point is one bucket of a deployment's or the fleet's history.
type Point struct {
	T     int64  `json:"t"`
	Stats *Stats `json:"s"`
}
type Line struct {
	ID     string  `json:"id"`
	Points []Point `json:"points"`
}

var ranges = map[string]time.Duration{"24h": 30 * time.Minute, "7d": 3 * time.Hour}

// Series is a model's history, one line per deployment; with model "" it is
// one line for the whole fleet.
func (s *Store) Series(model, rng string) (lines []Line, bucket time.Duration, ok bool) {
	bucket, ok = ranges[rng]
	if !ok {
		return nil, 0, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	cut, b := s.now().Add(-Windows[rng]).Unix(), int64(bucket.Seconds())
	acc := map[string]map[int64]*sum{}
	for k, m := range s.cells {
		g := s.key(k)
		if g.model == "" || model != "" && g.model != model {
			continue
		}
		id := "fleet"
		if model != "" {
			id = depID(g)
		}
		if acc[id] == nil {
			acc[id] = map[int64]*sum{}
		}
		in := s.site(k.node).Intensity
		for ts, c := range m {
			if ts <= cut {
				continue
			}
			// A step ends at ts, so it belongs to the bucket before a boundary.
			bk := (ts - 1) / b * b
			if acc[id][bk] == nil {
				acc[id][bk] = &sum{}
			}
			acc[id][bk].add(k, ts, c, in)
		}
	}
	for id, bs := range acc {
		l := Line{ID: id}
		for t, a := range bs {
			l.Points = append(l.Points, Point{t, a.stats(float64(a.last-a.first)+stepSec, false)})
		}
		sort.Slice(l.Points, func(i, j int) bool { return l.Points[i].T < l.Points[j].T })
		lines = append(lines, l)
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].ID < lines[j].ID })
	return lines, bucket, true
}
