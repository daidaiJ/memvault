package main

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"time"
)

var benchBodies = []string{
	"今天下午把主服务的读路径切到了新的缓存层，旧路径留作兜底，月底再评估",
	"记忆服务按分发的鉴权 key 做多租户隔离，各自的记忆不能互相看见，否则一次漏写 where 就会串数据",
	"夜间治理任务负责把过期的短期记忆压缩归档，避免空位长期占用磁盘，同时保留可追溯的 archive 表",
	"中文分词用二元组补强以后，搜对象存储和时间线这种词也能命中，两个字的词不再漏召回",
	"冷层正文先用 zstd 压过再落盘，热数据继续留在 sqlite 里，冷热分界按 tier 和最后使用时间划分",
	"网关入站按域名分流，两条路径一条走缓存一条直连上游，灰度期间两条都留着",
	"上游额度按套餐结算，换供应商时把模型优先级对调，再清掉旧的后端条目和请求头",
	"记忆的 slot 用来判定冲突，比如 host:example.os 这种，新值生效时旧值置为 superseded 并记 valid_to",
	"检索默认返回紧凑记录，正文按需再取，单条约二十多个 token，一次检索控制在两百 token 以内",
	"归档表只存压缩后的 blob 和少量索引列，恢复时按 id 解压回 memories 表",
}

var benchTags = []string{
	"example", "gateway", "memory", "sqlite", "routing", "预算", "缓存", "时间线", "归档", "多租户",
	"分词", "对象存储", "冷热分层", "鉴权", "快照", "治理", "偏好", "事实", "事件", "任务",
}

var kinds = []string{"pref", "fact", "event", "task", "proc"}

func runBench(dir string, mirror bool) error {
	os.RemoveAll(filepath.Join(dir, "bench"))
	os.MkdirAll(filepath.Join(dir, "bench"), 0o750)
	st, err := OpenTenant(filepath.Join(dir, "bench"), "bench", mirror)
	if err != nil {
		return err
	}
	defer st.Close()

	rng := rand.New(rand.NewSource(42))
	n := 20000
	if v, err := strconv.Atoi(os.Getenv("BENCH_ROWS")); err == nil && v > 0 {
		n = v
	}
	base := time.Now().Unix() - 240*86400

	var lat []time.Duration
	start := time.Now()
	for i := 0; i < n; i++ {
		kind := kinds[rng.Intn(len(kinds))]
		body := benchBodies[rng.Intn(len(benchBodies))] + " #" + strconv.Itoa(i)
		tags := []string{benchTags[rng.Intn(len(benchTags))], benchTags[rng.Intn(len(benchTags))]}
		t0 := time.Now()
		if _, _, err := st.Save(SaveReq{
			Kind: kind, Title: "", Body: body, Tags: tags,
			Importance: rng.Intn(5) + 1,
			OccurredAt: base + int64(i*10),
		}); err != nil {
			return fmt.Errorf("save %d: %w", i, err)
		}
		lat = append(lat, time.Since(t0))
	}
	saveTotal := time.Since(start)
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	fmt.Fprintf(os.Stderr, "bench: saved %d rows in %.1fs\n", n, saveTotal.Seconds())

	queries := []struct {
		name string
		q    string
		tags []string
	}{
		{"en-term", "gateway", nil},
		{"cn-2char", "网关", nil},
		{"cn-4char", "对象存储", nil},
		{"mixed", "example 记忆", nil},
		{"tag-only", "", []string{"时间线"}},
	}
	qr := map[string]map[string]float64{}
	for _, q := range queries {
		req := SearchReq{Query: q.q, Limit: 8, Tags: q.tags}
		var ts []float64
		for i := 0; i < 100; i++ {
			t0 := time.Now()
			res, err := st.Search(req)
			if err != nil {
				return fmt.Errorf("search %s: %w", q.name, err)
			}
			ts = append(ts, float64(time.Since(t0).Microseconds())/1000)
			if i == 0 && len(res.Hits) == 0 {
				qr[q.name] = map[string]float64{"hits": 0}
			}
		}
		sort.Float64s(ts)
		m := map[string]float64{
			"p50": pct(ts, 0.50),
			"p95": pct(ts, 0.95),
			"p99": pct(ts, 0.99),
			"max": ts[len(ts)-1],
		}
		if res, _ := st.Search(req); len(res.Hits) > 0 {
			m["hits"] = float64(len(res.Hits))
			m["top_score"] = res.Hits[0].Score
		}
		qr[q.name] = m
		fmt.Fprintf(os.Stderr, "bench: search %s p50=%.1fms\n", q.name, m["p50"])
	}

	// profile: direct column reads backed by the partial mem_profile index
	var profileLat []float64
	profileRows := 0
	for i := 0; i < 100; i++ {
		t0 := time.Now()
		pf, err := st.Profile(8, 8)
		if err != nil {
			return fmt.Errorf("profile: %w", err)
		}
		profileLat = append(profileLat, float64(time.Since(t0).Microseconds())/1000)
		for _, ms := range pf {
			profileRows += len(ms)
		}
	}
	sort.Float64s(profileLat)
	profileRows /= 100
	fmt.Fprintf(os.Stderr, "bench: profile p50=%.1fms\n", pct(profileLat, 0.50))

	// tag_counts: one grouped lookup over the memory_tags relation
	var tagCountLat []float64
	tagProbe := []string{"预算", "缓存", "时间线", "sqlite"}
	for i := 0; i < 100; i++ {
		t0 := time.Now()
		if _, err := st.tagCounts(tagProbe); err != nil {
			return fmt.Errorf("tag counts: %w", err)
		}
		tagCountLat = append(tagCountLat, float64(time.Since(t0).Microseconds())/1000)
	}
	sort.Float64s(tagCountLat)
	fmt.Fprintf(os.Stderr, "bench: tag_counts p50=%.1fms\n", pct(tagCountLat, 0.50))

	// digest: one cold scan, then version-cached hits, then a forced miss
	// where eight callers coalesce onto one rebuild.
	t0 := time.Now()
	digest, err := st.TagDigest(20)
	if err != nil {
		return fmt.Errorf("digest cold: %w", err)
	}
	digestColdMS := float64(time.Since(t0).Microseconds()) / 1000
	var digestWarm []float64
	for i := 0; i < 100; i++ {
		t0 := time.Now()
		if _, err := st.TagDigest(20); err != nil {
			return fmt.Errorf("digest warm: %w", err)
		}
		digestWarm = append(digestWarm, float64(time.Since(t0).Microseconds())/1000)
	}
	sort.Float64s(digestWarm)
	fmt.Fprintf(os.Stderr, "bench: digest cold=%.1fms warm_p50=%.2fms\n", digestColdMS, pct(digestWarm, 0.50))

	if _, _, err := st.Save(SaveReq{Kind: "fact", Body: "digest invalidation probe", Tags: []string{"预算"}}); err != nil {
		return fmt.Errorf("digest probe save: %w", err)
	}
	missBefore := counterValue(metrics.digestTotal, "miss")
	coalescedBefore := counterValue(metrics.digestTotal, "coalesced")
	var digestBurst []float64
	var dmu sync.Mutex
	gate := make(chan struct{})
	var dwg sync.WaitGroup
	burstStart := time.Now()
	for w := 0; w < 8; w++ {
		dwg.Add(1)
		go func() {
			defer dwg.Done()
			<-gate
			t0 := time.Now()
			st.TagDigest(20)
			dmu.Lock()
			digestBurst = append(digestBurst, float64(time.Since(t0).Microseconds())/1000)
			dmu.Unlock()
		}()
	}
	close(gate)
	dwg.Wait()
	digestBurstWall := time.Since(burstStart)
	sort.Float64s(digestBurst)
	digestMisses := counterValue(metrics.digestTotal, "miss") - missBefore
	digestCoalesced := counterValue(metrics.digestTotal, "coalesced") - coalescedBefore
	fmt.Fprintf(os.Stderr, "bench: digest burst %.1fms misses=%d coalesced=%d\n",
		float64(digestBurstWall.Microseconds())/1000, digestMisses, digestCoalesced)

	// concurrent search latency, 8 workers
	conc := 8
	per := 100
	t0 = time.Now()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var latC []float64
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				st0 := time.Now()
				q := queries[(w+i)%len(queries)]
				st.Search(SearchReq{Query: q.q, Limit: 8, Tags: q.tags})
				mu.Lock()
				latC = append(latC, float64(time.Since(st0).Microseconds())/1000)
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	concTotal := time.Since(t0)
	sort.Float64s(latC)
	fmt.Fprintf(os.Stderr, "bench: concurrent %.2fs rps=%.0f\n", concTotal.Seconds(), float64(conc*per)/concTotal.Seconds())

	// delta / timeline
	t0 = time.Now()
	delta, err := st.Delta(time.Now().Unix()-7*86400, 0, "day")
	if err != nil {
		return err
	}
	deltaMS := float64(time.Since(t0).Microseconds()) / 1000
	t0 = time.Now()
	tl, err := st.Timeline(0, 0, "occurred", nil, 50)
	if err != nil {
		return err
	}
	timelineMS := float64(time.Since(t0).Microseconds()) / 1000
	fmt.Fprintf(os.Stderr, "bench: delta=%.1fms timeline=%.1fms\n", deltaMS, timelineMS)

	// expire + archive a slice, measure storage reclaimed
	t0 = time.Now()
	var ids []int64
	rows, _ := st.db.Query(`select id from memories order by created_at limit 2000`)
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	statsBefore, _ := st.Stats()
	archived, err := st.Archive(ids, "bench")
	if err != nil {
		return err
	}
	archiveMS := float64(time.Since(t0).Microseconds()) / 1000
	fmt.Fprintf(os.Stderr, "bench: archive %.1fms rows=%d\n", archiveMS, archived)
	opt, _ := st.Maint("optimize")
	cp, _ := st.Maint("checkpoint")
	vac, _ := st.Maint("vacuum")
	statsAfter, _ := st.Stats()

	// markdown sidecar size
	var mdCount int
	var mdBytes int64
	filepath.Walk(filepath.Join(dir, "bench", "markdown"), func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			mdCount++
			mdBytes += info.Size()
		}
		return nil
	})

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	out := map[string]any{
		"backend":      backend,
		"rows":         n,
		"save_total_s": round2(saveTotal.Seconds()),
		"save_p50_ms":  round2(float64(lat[len(lat)/2].Microseconds()) / 1000),
		"save_p95_ms":  round2(float64(lat[int(float64(len(lat))*0.95)].Microseconds()) / 1000),
		"save_p99_ms":  round2(float64(lat[int(float64(len(lat))*0.99)].Microseconds()) / 1000),
		"search":       qr,
		"profile": map[string]any{
			"p50_ms": round2(pct(profileLat, 0.50)), "p95_ms": round2(pct(profileLat, 0.95)),
			"p99_ms": round2(pct(profileLat, 0.99)), "rows": profileRows,
		},
		"tag_counts": map[string]any{
			"p50_ms": round2(pct(tagCountLat, 0.50)), "p95_ms": round2(pct(tagCountLat, 0.95)),
			"p99_ms": round2(pct(tagCountLat, 0.99)),
		},
		"digest": map[string]any{
			"tags": digest.Total, "cold_ms": round2(digestColdMS),
			"warm_p50_ms": round2(pct(digestWarm, 0.50)), "warm_p99_ms": round2(pct(digestWarm, 0.99)),
			"burst_wall_ms": round2(float64(digestBurstWall.Microseconds()) / 1000),
			"burst_p99_ms":  round2(pct(digestBurst, 0.99)),
			"burst_misses":  digestMisses, "burst_coalesced": digestCoalesced,
		},
		"concurrent": map[string]any{
			"workers": conc, "requests": conc * per, "wall_s": round2(concTotal.Seconds()),
			"rps":    round2(float64(conc*per) / concTotal.Seconds()),
			"p50_ms": round2(pct(latC, 0.50)),
			"p95_ms": round2(pct(latC, 0.95)),
			"p99_ms": round2(pct(latC, 0.99)),
		},
		"delta_ms":      round2(deltaMS),
		"delta_buckets": len(delta.Buckets),
		"timeline_ms":   round2(timelineMS),
		"timeline_rows": len(tl),
		"archive": map[string]any{
			"rows": archived, "ms": round2(archiveMS),
			"optimize": opt, "checkpoint": cp, "vacuum": vac,
		},
		"db_before":  statsBefore,
		"db_after":   statsAfter,
		"markdown":   map[string]any{"files": mdCount, "bytes": mdBytes},
		"go_heap_mb": round2(float64(ms.HeapAlloc) / 1048576),
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
	return nil
}

func round2(f float64) float64 {
	return float64(int64(f*100+0.5)) / 100
}

func pct(ts []float64, p float64) float64 {
	if len(ts) == 0 {
		return 0
	}
	i := int(float64(len(ts)) * p)
	if i >= len(ts) {
		i = len(ts) - 1
	}
	return ts[i]
}

func counterValue(c *counterVec, key string) uint64 {
	for _, s := range c.snapshot() {
		if s.key == key {
			return s.value
		}
	}
	return 0
}
