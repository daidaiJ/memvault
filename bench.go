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

	queries := []struct {
		name string
		q    string
	}{
		{"en-term", "gateway"},
		{"cn-2char", "网关"},
		{"cn-4char", "对象存储"},
		{"mixed", "example 记忆"},
		{"tag-only", ""},
	}
	qr := map[string]map[string]float64{}
	for _, q := range queries {
		req := SearchReq{Query: q.q, Limit: 8}
		if q.name == "tag-only" {
			req.Tags = []string{"时间线"}
		}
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
			"p50": ts[len(ts)/2],
			"p95": ts[int(float64(len(ts))*0.95)],
			"max": ts[len(ts)-1],
		}
		if res, _ := st.Search(req); len(res.Hits) > 0 {
			m["hits"] = float64(len(res.Hits))
			m["top_score"] = res.Hits[0].Score
		}
		qr[q.name] = m
	}

	// concurrent search latency, 8 workers
	conc := 8
	per := 100
	t0 := time.Now()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var latC []float64
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				st0 := time.Now()
				st.Search(SearchReq{Query: queries[(w+i)%len(queries)].q, Limit: 8})
				mu.Lock()
				latC = append(latC, float64(time.Since(st0).Microseconds())/1000)
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	concTotal := time.Since(t0)
	sort.Float64s(latC)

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
		"search":       qr,
		"concurrent": map[string]any{
			"workers": conc, "requests": conc * per, "wall_s": round2(concTotal.Seconds()),
			"rps":    round2(float64(conc*per) / concTotal.Seconds()),
			"p50_ms": round2(latC[len(latC)/2]),
			"p95_ms": round2(latC[int(float64(len(latC))*0.95)]),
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
