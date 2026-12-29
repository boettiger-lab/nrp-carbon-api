package main

import (
	"net/http"
	"sync"
	"time"

	"github.com/boettiger-lab/carbon-api/internal/fleet"
)

// cached serves f's result for ttl, so many open pages cost one computation.
func cached(ttl time.Duration, f func() any) func() any {
	var mu sync.Mutex
	var at time.Time
	var v any
	return func() any {
		mu.Lock()
		defer mu.Unlock()
		if v == nil || time.Since(at) > ttl {
			v, at = f(), time.Now()
		}
		return v
	}
}

// legacy is GET /api/v1/carbon as it was before models were grouped: a flat
// list with the old field names, one entry per model, site and GPU type.
func legacy(sn *fleet.Snapshot) map[string]any {
	val := func(p *float64, scale float64) float64 {
		if p == nil {
			return 0
		}
		return *p * scale
	}
	list := []map[string]any{}
	for _, m := range sn.Models {
		for _, d := range m.Deployments {
			if d.Live == nil {
				continue
			}
			l := d.Live
			e := map[string]any{
				"model_name": m.Name, "gpu_hardware": d.GPU, "gpu_count": d.GPUsPer * d.Replicas, "nodes": d.Nodes, "site": d.Site.Name,
				"power_watts": val(l.PowerWatts, 1), "power_metered": d.PowerMetered,
				"prompt_tokens_per_sec": l.PromptPerSec, "generation_tokens_per_sec": l.GenPerSec, "tokens_per_sec": l.PromptPerSec + l.GenPerSec,
				"carbon_intensity_kg_per_kwh": d.Site.Intensity, "co2_grams_per_hour": val(l.CO2PerHour, 1), "co2_mg_per_token": val(l.CO2Per1K, .001),
				"updated_at": sn.UpdatedAt,
			}
			if len(d.Nodes) > 0 {
				e["node"] = d.Nodes[0]
			}
			for w, st := range d.Windows {
				e["co2_mg_per_token_avg_"+w] = val(st.CO2Per1K, .001)
			}
			list = append(list, e)
		}
	}
	return map[string]any{"models": list, "updated_at": sn.UpdatedAt}
}

// legacySeries is GET /api/v1/carbon/timeseries. Prometheus holds 7 days, so
// range=30d has always returned at most that.
func legacySeries(w http.ResponseWriter, r *http.Request, s *fleet.Store) {
	rng := r.URL.Query().Get("range")
	switch rng {
	case "":
		rng = "24h"
	case "30d":
		rng = "7d"
	}
	lines, bucket, ok := s.Series("", rng)
	if !ok {
		http.Error(w, "range must be one of 24h, 7d, 30d", http.StatusBadRequest)
		return
	}
	pts := []map[string]any{}
	for _, l := range lines {
		for _, p := range l.Points {
			e := map[string]any{"t": p.T}
			if p.Stats.PowerWatts != nil {
				e["power_watts"], e["co2_grams_per_hour"] = *p.Stats.PowerWatts, *p.Stats.CO2PerHour
			}
			if p.Stats.CO2Per1K != nil {
				e["co2_mg_per_token"] = *p.Stats.CO2Per1K / 1000
			}
			pts = append(pts, e)
		}
	}
	writeJSON(w, map[string]any{"range": rng, "step": bucket.String(), "points": pts, "error": ""})
}
