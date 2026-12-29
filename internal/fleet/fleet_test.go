package fleet

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/boettiger-lab/carbon-api/internal/grid"
	"github.com/boettiger-lab/carbon-api/internal/prom"
)

type lab = map[string]string

var t0 = time.Unix(1_798_560_000, 0)

func sr(m lab, v ...float64) prom.RangeSeries {
	s := prom.RangeSeries{Metric: m}
	for i, x := range v {
		s.Points = append(s.Points, prom.RangePoint{Time: t0.Add(time.Duration(i) * Step), Value: x})
	}
	return s
}

type fake map[string][]prom.RangeSeries

func (f fake) Query(q string) ([]prom.Result, error) {
	if strings.Contains(q, "kube_node_labels") {
		n := func(node, zone, gpu string) prom.Result {
			return prom.Result{Metric: lab{"node": node, "label_topology_kubernetes_io_zone": zone, "label_nvidia_com_gpu_product": gpu}}
		}
		return []prom.Result{n("ca1", "ucsd-nrp", "NVIDIA-H200"), n("ca2", "ucsd-nrp", "NVIDIA-H200"), n("ne1", "unl", "NVIDIA-H200"), n("mo1", "mizzou", "NVIDIA-GH200")}, nil
	}
	return nil, nil
}
func (f fake) RangeQuery(q string, a, b time.Time, _ time.Duration) ([]prom.RangeSeries, error) {
	for name, x := range queries() {
		if x == q {
			m := lab{"namespace": "other", "pod": "bystander", "container": "c"}
			if name == "watts" {
				m["Hostname"] = "elsewhere"
			}
			return append([]prom.RangeSeries{sr(m, 0, 0, 0)}, f[name]...), nil
		}
	}
	return nil, nil
}

func pod(p string) lab { return lab{"namespace": "nrp-llm", "pod": p} }
func with(m lab, kv ...string) lab {
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}
func gpu(p, node string) lab {
	return with(pod(p), "Hostname", node, "modelName", "NVIDIA H200", "container", "c")
}
func up(p, model string) lab { return with(pod(p), "model_name", model, "container", "c") }

func approx(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s missing, want %v", name, want)
	}
	if math.Abs(*got-want) > 1e-3*math.Abs(want) {
		t.Errorf("%s = %v, want %v", name, *got, want)
	}
}

// The same model at two sites with the same energy per token, a third replica
// with no power sensor, and a replica split over two nodes.
func fixture(t *testing.T) *Snapshot {
	f := fake{
		"node":    {sr(with(pod("ca-inference-0"), "node", "ca1"), 1), sr(with(pod("ca-worker-0"), "node", "ca2"), 1), sr(with(pod("ne-0"), "node", "ne1"), 1), sr(with(pod("mo-0"), "node", "mo1"), 1)},
		"up":      {sr(up("ca-inference-0", "org/M"), 2), sr(up("ne-0", "org/M"), 1), sr(up("mo-0", "org/M"), 1)},
		"watts":   {sr(gpu("ca-inference-0", "ca1"), 600), sr(gpu("ca-worker-0", "ca2"), 400), sr(gpu("ne-0", "ne1"), 1000), sr(with(pod("tei-0"), "Hostname", "ne1", "modelName", "A10"), 87)},
		"gpus":    {sr(gpu("ca-inference-0", "ca1"), 4), sr(gpu("ca-worker-0", "ca2"), 4), sr(gpu("ne-0", "ne1"), 8)},
		"prompt":  {sr(pod("ca-inference-0"), 270000), sr(pod("ne-0"), 270000), sr(pod("mo-0"), 900000)},
		"cached":  {sr(pod("ca-inference-0"), 0), sr(pod("ne-0"), 180000)},
		"gen":     {sr(pod("ca-inference-0"), 30000), sr(pod("ne-0"), 30000), sr(pod("mo-0"), 30000)},
		"reqs":    {sr(pod("ca-inference-0"), 30), sr(pod("ne-0"), 20), sr(pod("mo-0"), 50)},
		"decode":  {sr(pod("ca-inference-0"), 600), sr(pod("ne-0"), 300), sr(pod("mo-0"), 300)},
		"busy":    {sr(pod("ca-inference-0"), 1), sr(pod("ne-0"), 0.5), sr(pod("mo-0"), 1)},
		"kv":      {sr(pod("ca-inference-0"), 90), sr(pod("ne-0"), 30)},
		"drafted": {sr(pod("ca-inference-0"), 1000), sr(pod("ne-0"), 3000)},
		"accepts": {sr(pod("ca-inference-0"), 900), sr(pod("ne-0"), 1500)},
		"preempt": {sr(pod("ca-inference-0"), 7)},
	}
	s := New(f)
	s.now = func() time.Time { return t0 }
	for _, err := range []error{s.refreshNodes(), s.refreshLive(), s.ingest(t0, t0)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return s.Snapshot()
}

func TestOneModelManySites(t *testing.T) {
	sn := fixture(t)
	if len(sn.Models) != 1 || len(sn.Models[0].Deployments) != 3 {
		t.Fatalf("want one model with three sites, got %+v", sn.Models)
	}
	m := sn.Models[0]
	ca, ne, mo := m.Deployments[0], m.Deployments[1], m.Deployments[2]
	if ca.Site.Subregion != "CAMX" || ne.Site.Subregion != "MROW" || mo.Site.Subregion != "SRMW" {
		t.Fatalf("sites out of order: %v %v %v", ca.Site, ne.Site, mo.Site)
	}
	// 1000 W × 300 s over 300K tokens = 1 J per 1K tokens... at both sites.
	for _, w := range []*Stats{ca.Live, ca.Windows["24h"]} {
		approx(t, "ca power, worker included", w.PowerWatts, 1000)
		approx(t, "ca J/1K", w.JPer1K, 1000)
		approx(t, "ca mg/1K", w.CO2Per1K, 1000/3.6*grid.Rates["CAMX"])
	}
	approx(t, "ne J/1K", ne.Live.JPer1K, 1000)
	// Equal energy: the CO₂ ratio is the grids' ratio and nothing else.
	approx(t, "grid ratio", ref(*ne.Live.CO2Per1K / *ca.Live.CO2Per1K), grid.Rates["MROW"]/grid.Rates["CAMX"])
	// Two thirds of the prompt cached: 120K tokens computed.
	approx(t, "ne J/1K uncached", ne.Live.JPer1KNew, 2500)
	if ca.GPUsPer != 8 {
		t.Errorf("split replica has %d GPUs, want 8", ca.GPUsPer)
	}
	if sn.OtherWatts != 87 {
		t.Errorf("other power %v, want 87", sn.OtherWatts)
	}
}

func TestUnmeteredReplicaDoesNotDiluteEnergy(t *testing.T) {
	m := fixture(t).Models[0]
	mo := m.Deployments[2]
	if mo.PowerMetered || mo.Live.PowerWatts != nil || mo.Live.JPer1K != nil || mo.Live.CO2Per1K != nil {
		t.Errorf("replica without a power sensor reports energy: %+v", mo.Live)
	}
	approx(t, "model J/1K, metered tokens only", m.Live.JPer1K, 1000)
	approx(t, "model power", m.Live.PowerWatts, 2000)
	if w := m.Windows["24h"]; w.Requests != 100 || w.MeteredReqs != 50 {
		t.Errorf("requests %v, metered %v, want 100 and 50", w.Requests, w.MeteredReqs)
	}
	if m.Live.MeteredPct > 40 || m.Live.MeteredPct < 38 {
		t.Errorf("metered share %v, want 600K of 1.53M", m.Live.MeteredPct)
	}
}

func TestDecodeIsPerRequestTimesRunning(t *testing.T) {
	m := fixture(t).Models[0]
	check := func(name string, s *Stats) {
		if *s.Decode != round(*s.PerRequest**s.Running, 1) {
			t.Errorf("%s: %v × %v != %v", name, *s.PerRequest, *s.Running, *s.Decode)
		}
	}
	check("model", m.Live)
	for _, d := range m.Deployments {
		check(d.ID, d.Live)
	}
	// 300 request-seconds in the half of the step it was busy: 2 at a time.
	approx(t, "ne running", m.Deployments[1].Live.Running, 2)
}

func TestEngineMetrics(t *testing.T) {
	m := fixture(t).Models[0]
	for _, s := range []*Stats{m.Live, m.Windows["24h"]} {
		approx(t, "kv mean, replicas that report it", s.KVMean, 60)
		approx(t, "kv peak", s.KVPeak, 90)
		approx(t, "acceptance, ratio of totals", s.SpecAccept, 60)
		if s.Preempted != 7 {
			t.Errorf("preemptions %v, want 7", s.Preempted)
		}
	}
	if mo := m.Deployments[2].Live; mo.KVMean != nil || mo.SpecAccept != nil {
		t.Errorf("replica without the metrics reports them: %+v", mo)
	}
}

func TestMovedPodSplitsBySite(t *testing.T) {
	f := fake{
		"node":  {sr(with(pod("a-0"), "node", "ca1"), 1), {Metric: with(pod("a-0"), "node", "ne1"), Points: []prom.RangePoint{{Time: t0.Add(Step), Value: 1}}}},
		"up":    {sr(up("a-0", "org/M"), 1, 1)},
		"watts": {sr(gpu("a-0", "ca1"), 500), {Metric: gpu("a-0", "ne1"), Points: []prom.RangePoint{{Time: t0.Add(Step), Value: 500}}}},
		"gen":   {sr(pod("a-0"), 9000, 9000)},
	}
	s := New(f)
	s.now = func() time.Time { return t0.Add(Step) }
	if err := s.refreshNodes(); err != nil {
		t.Fatal(err)
	}
	if err := s.ingest(t0, t0.Add(Step)); err != nil {
		t.Fatal(err)
	}
	if d := s.Snapshot().Models[0].Deployments; len(d) != 2 || d[0].Windows["7d"].GenTokens != 9000 {
		t.Errorf("a pod that moved should be two sites, got %d", len(d))
	}
}

func TestOneNamePerGPU(t *testing.T) {
	for in, want := range map[string]string{"NVIDIA A100-SXM4-80GB": "A100 SXM4 80GB", "NVIDIA A100 SXM4 80GB": "A100 SXM4 80GB", "NVIDIA RTX 5000 Ada Generation": "RTX 5000 Ada"} {
		if got := gpuName(in); got != want {
			t.Errorf("%q = %q, want %q", in, got, want)
		}
	}
}

func TestUnmappedZoneIsNotCalifornia(t *testing.T) {
	if s := grid.Lookup("singapore"); s.Subregion != "" || s.Intensity != grid.USAverage {
		t.Errorf("unmapped zone got %+v", s)
	}
	for z, sub := range map[string]string{"ucsd-sdsc-expanse": "CAMX", "ucsd-nrp": "CAMX", "mghpcc400": "NEWE", "unm": "AZNM", "ann-arbor": "RFCM"} {
		if s := grid.Lookup(z); s.Subregion != sub || s.Intensity != grid.Rates[sub] {
			t.Errorf("%s = %+v, want %s", z, s, sub)
		}
	}
}

// A telemetry gap (no pod location, no power) neither moves a replica to an
// unknown site nor lowers its mean power.
func TestTelemetryGap(t *testing.T) {
	f := fake{
		"node":  {sr(with(pod("a-0"), "node", "ca1"), 1)},
		"up":    {sr(up("a-0", "org/M"), 1, 1, 1)},
		"watts": {sr(gpu("a-0", "ca1"), 500)},
		"gen":   {sr(pod("a-0"), 9000, 9000, 9000)},
	}
	s := New(f)
	s.now = func() time.Time { return t0.Add(2 * Step) }
	if err := s.refreshNodes(); err != nil {
		t.Fatal(err)
	}
	if err := s.ingest(t0, t0.Add(2*Step)); err != nil {
		t.Fatal(err)
	}
	d := s.Snapshot().Models[0].Deployments
	if len(d) != 1 || d[0].Site.Subregion != "CAMX" {
		t.Fatalf("gap split the replica: %+v", d)
	}
	w := d[0].Windows["24h"]
	approx(t, "power", w.PowerWatts, 500)
	approx(t, "J/1K over the metered step", w.JPer1K, 500*300/9.0)
	approx(t, "metered share", &w.MeteredPct, 33.3)
}

// twoServers answers in turn from two servers with different holes.
type twoServers struct {
	n     int
	holes [2]map[int64]bool
}

func (*twoServers) Query(string) ([]prom.Result, error) { return nil, nil }
func (f *twoServers) RangeQuery(q string, a, b time.Time, _ time.Duration) ([]prom.RangeSeries, error) {
	i := f.n % 2
	f.n++
	s := prom.RangeSeries{Metric: pod("a-0")}
	for ts := a; !ts.After(b); ts = ts.Add(Step) {
		h, st := f.holes[i], int64(stepSec)
		if h[ts.Unix()] {
			continue
		}
		v := 100.0
		if h[ts.Unix()-st] || h[ts.Unix()+st] {
			v = 40 // part of a window
		}
		s.Points = append(s.Points, prom.RangePoint{Time: ts, Value: v})
	}
	return []prom.RangeSeries{s}, nil
}

func TestHolesFilledFromTheOtherServer(t *testing.T) {
	at := func(i int) int64 { return t0.Add(time.Duration(i) * Step).Unix() }
	f := &twoServers{holes: [2]map[int64]bool{{at(2): true, at(3): true}, {at(7): true}}}
	r, err := New(f).complete("q", t0, t0.Add(9*Step))
	if err != nil || len(r) != 1 || len(r[0].Points) != 10 {
		t.Fatalf("want one series of 10 steps, got %+v (%v)", r, err)
	}
	for i, p := range r[0].Points {
		if p.Value != 100 {
			t.Errorf("step %d = %v, a partial window was kept", i, p.Value)
		}
	}
	if f.n != 2 {
		t.Errorf("%d attempts, want 2", f.n)
	}
}

func TestStepWithoutPowerAnywhereIsDropped(t *testing.T) {
	r := map[string][]prom.RangeSeries{}
	for _, n := range needed {
		r[n] = []prom.RangeSeries{sr(with(pod("a-0"), "model_name", "org/M", "Hostname", "ca1"), 1, 1)}
	}
	r["watts"] = []prom.RangeSeries{sr(gpu("a-0", "ca1"), 500)}
	tb, _, _ := build(r, nil)
	n := 0
	for _, m := range tb {
		n += len(m)
	}
	if n != 1 {
		t.Errorf("%d steps kept, want the one with every metric", n)
	}
}

// Every vLLM query must drop duplicate scrapes before it adds anything up.
func TestQueriesCountEachScrapeOnce(t *testing.T) {
	for name, q := range queries() {
		if strings.Contains(q, "vllm:") && !strings.Contains(q, "sum by (namespace, pod) (avg without (job, service") && !strings.Contains(q, "model_name) (avg without (job, service") {
			t.Errorf("%s adds up duplicate scrapes: %s", name, q)
		}
	}
}
