package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed index.html logo.png
var staticFS embed.FS

const (
	defaultPort       = "3002"
	defaultLibraryDir = "/home/mf/.config/seanime/anime"
	defaultALUser     = "hifebriansyah"
	offlineCacheDir   = "/home/mf/.config/seanime/fanime-offline"
	dlHistoryPath     = "/home/mf/.config/seanime/fanime-dl-history.json"
)

var (
	configPath     = "/home/mf/.config/seanime/fanime-config.json"
	listsCachePath = "/home/mf/.config/seanime/fanime-lists-cache.json"
)

type Config struct {
	AniListUser       string   `json:"aniListUser"`
	LibraryDir        string   `json:"libraryDir"`
	RateLimitKBps     int      `json:"rateLimitKBps"`
	AutoDlEnabled     bool     `json:"autoDlEnabled"`
	AutoDlIntervalMin int      `json:"autoDlIntervalMin"`
	Providers         []string `json:"providers"`
	LocalListIDs      []int    `json:"localListIds"`
	ExcludedListIDs   []int    `json:"excludedListIds,omitempty"`
}

type DownloadJob struct {
	MediaID         int     `json:"mediaId"`
	Title           string  `json:"title"`
	Episode         int     `json:"episode"`
	Provider        string  `json:"provider"`
	State           string  `json:"state"` // queued, fetching, downloading, done, error
	DownloadedBytes int64   `json:"downloadedBytes"`
	TotalBytes      int64   `json:"totalBytes"`
	SpeedBps        float64 `json:"speedBps"`
	Percent         int     `json:"percent"`
	Playable        bool    `json:"playable"` // enough is here to start watching
	Error           string  `json:"error,omitempty"`
	Tier            int     `json:"-"` // 0=manual, 1=myList, 2=top10
}

type AnimeSummary struct {
	ID            int    `json:"id"`
	IDMal         int    `json:"idMal"`
	Title         string `json:"title"`
	Studio        string `json:"studio"`
	Cover          string `json:"cover"`
	Banner         string `json:"banner"`
	Status         string `json:"status"`
	Episodes       int    `json:"episodes"`
	AiredEpisodes  int    `json:"airedEpisodes"`
	DownloadedEps  []int  `json:"downloadedEps"`
	Source         string `json:"source,omitempty"`
}

type EpisodeInfo struct {
	Number          int          `json:"number"`
	Downloaded      bool         `json:"downloaded"`
	SizeBytes       int64        `json:"sizeBytes"`
	DownloadJob     *DownloadJob `json:"downloadJob,omitempty"`
}


type DownloadHistoryItem struct {
	MediaID     int    `json:"mediaId"`
	Title       string `json:"title"`
	Episode     int    `json:"episode"`
	Provider    string `json:"provider"`
	State       string `json:"state"`
	SizeBytes   int64  `json:"sizeBytes"`
	Auto        bool   `json:"auto"`
	Error       string `json:"error,omitempty"`
	CompletedAt int64  `json:"completedAt"`
}

var (
	dlHistoryMu sync.Mutex
	dlHistory   []DownloadHistoryItem
)

func loadDownloadHistory() {
	dlHistoryMu.Lock()
	defer dlHistoryMu.Unlock()
	if raw, err := os.ReadFile(dlHistoryPath); err == nil {
		_ = json.Unmarshal(raw, &dlHistory)
	}
}

func recordDownloadHistory(job *DownloadJob) {
	if job == nil || (job.State != "done" && job.State != "error") {
		return
	}
	dlHistoryMu.Lock()
	defer dlHistoryMu.Unlock()
	item := DownloadHistoryItem{
		MediaID:     job.MediaID,
		Title:       job.Title,
		Episode:     job.Episode,
		Provider:    job.Provider,
		State:       job.State,
		SizeBytes:   job.TotalBytes,
		Auto:        job.Tier > 0,
		Error:       job.Error,
		CompletedAt: time.Now().Unix(),
	}
	dlHistory = append([]DownloadHistoryItem{item}, dlHistory...)
	if len(dlHistory) > 500 {
		dlHistory = dlHistory[:500]
	}
	_ = os.MkdirAll(filepath.Dir(dlHistoryPath), 0o755)
	if data, err := json.Marshal(dlHistory); err == nil {
		_ = os.WriteFile(dlHistoryPath, data, 0o644)
	}
}

var (
	cfgMu     sync.RWMutex
	cfg       Config
	dlMu      sync.RWMutex
	activeJob *DownloadJob
	queueJobs []*DownloadJob
	recentMap = map[string]*DownloadJob{} // key: "mediaId:ep"
	jobNotify = make(chan struct{}, 64)
	titleCache  = map[int]string{}
	titleMu     sync.RWMutex
	detailCache = map[int]cachedDetail{}
	detailMu    sync.RWMutex
	listsMu        sync.RWMutex
	cachedMy       []AnimeSummary
	cachedToday    []AnimeSummary
	cachedWeek     []AnimeSummary
	listsAt        time.Time
	alCoolMu       sync.RWMutex
	alCoolUntil    time.Time
	skipMu         sync.RWMutex
	skipCache      = map[string]map[string]any{}
	skipFetching   = map[string]bool{}
	reInvalid      = regexp.MustCompile(`[\\/:*?"<>|]`)
	reSpaces   = regexp.MustCompile(`\s+`)
	reEpNum    = regexp.MustCompile(`(?i)Episode\s+(\d+)`)
)

func loadConfig() {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	cfg = Config{
		AniListUser:       defaultALUser,
		LibraryDir:        defaultLibraryDir,
		RateLimitKBps:     1024,
		AutoDlEnabled:     true,
		AutoDlIntervalMin: 30,
		Providers:         []string{"animeheaven", "animegg"},
	}
	if data, err := os.ReadFile(configPath); err == nil {
		_ = json.Unmarshal(data, &cfg)
	}
	if cfg.AniListUser == "" {
		cfg.AniListUser = defaultALUser
	}
	if cfg.LibraryDir == "" {
		cfg.LibraryDir = defaultLibraryDir
	}
	if len(cfg.Providers) == 0 {
		cfg.Providers = []string{"animeheaven", "animegg"}
	}
	if cfg.AutoDlIntervalMin <= 0 {
		cfg.AutoDlIntervalMin = 30
	}
	saveConfigLocked()
}

func saveConfigLocked() {
	_ = os.MkdirAll(filepath.Dir(configPath), 0o755)
	if data, err := json.MarshalIndent(cfg, "", "  "); err == nil {
		_ = os.WriteFile(configPath, data, 0o644)
	}
}

var (
	offlineSyncMu  sync.Mutex
	offlineSyncing bool
)

func offlineDetailPath(id int) string {
	return filepath.Join(offlineCacheDir, "details", fmt.Sprintf("%d.json", id))
}

func offlineImagePath(id int, kind string) string {
	if kind != "banner" {
		kind = "cover"
	}
	return filepath.Join(offlineCacheDir, "images", fmt.Sprintf("%d_%s", id, kind))
}

func extractRawImageURL(u string) string {
	if strings.HasPrefix(u, "/api/image") {
		if parsed, err := url.Parse(u); err == nil {
			return parsed.Query().Get("url")
		}
		return ""
	}
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return u
	}
	return ""
}

func localImageURL(id int, kind string, remoteURL string) string {
	if id <= 0 {
		return remoteURL
	}
	if strings.HasPrefix(remoteURL, "/api/image") {
		return remoteURL
	}
	if remoteURL == "" {
		if _, err := os.Stat(offlineImagePath(id, kind)); err == nil {
			return fmt.Sprintf("/api/image?id=%d&kind=%s", id, kind)
		}
		return ""
	}
	return fmt.Sprintf("/api/image?id=%d&kind=%s&url=%s", id, kind, url.QueryEscape(remoteURL))
}

func saveOfflineDetail(id int, media map[string]any) {
	if id <= 0 || media == nil {
		return
	}
	p := offlineDetailPath(id)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if data, err := json.Marshal(media); err == nil {
		_ = os.WriteFile(p, data, 0o644)
	}
}

func loadOfflineDetail(id int) (map[string]any, bool) {
	if id <= 0 {
		return nil, false
	}
	raw, err := os.ReadFile(offlineDetailPath(id))
	if err != nil {
		return nil, false
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

func fetchAndSaveOfflineImage(id int, kind string, rawURL string) ([]byte, string, error) {
	p := offlineImagePath(id, kind)
	if data, err := os.ReadFile(p); err == nil && len(data) > 0 {
		return data, http.DetectContentType(data), nil
	}
	if rawURL == "" {
		return nil, "", fmt.Errorf("empty image url")
	}
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("image HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 15<<20))
	if err != nil || len(data) == 0 {
		return nil, "", fmt.Errorf("empty image body")
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, data, 0o644)
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = http.DetectContentType(data)
	}
	return data, ct, nil
}

func ensureOfflineAnimeCached(id int, rawCover string, rawBanner string) bool {
	if id <= 0 {
		return false
	}
	hitNetwork := false
	media, ok := loadOfflineDetail(id)
	if !ok {
		if m, err := fetchAnimeDetail(id); err == nil && m != nil {
			media = m
			hitNetwork = true
		}
	}
	if media != nil {
		if rawCover == "" {
			if covObj, ok := media["coverImage"].(map[string]any); ok {
				if v, ok := covObj["large"].(string); ok {
					rawCover = v
				}
			}
		}
		if rawBanner == "" {
			rawBanner, _ = media["bannerImage"].(string)
		}
	}
	if rawCover != "" {
		if _, err := os.Stat(offlineImagePath(id, "cover")); err != nil {
			_, _, _ = fetchAndSaveOfflineImage(id, "cover", rawCover)
		}
	}
	if rawBanner != "" {
		if _, err := os.Stat(offlineImagePath(id, "banner")); err != nil {
			_, _, _ = fetchAndSaveOfflineImage(id, "banner", rawBanner)
		}
	}
	return hitNetwork
}

func syncOfflineCache(groups ...[]AnimeSummary) {
	offlineSyncMu.Lock()
	if offlineSyncing {
		offlineSyncMu.Unlock()
		return
	}
	offlineSyncing = true
	offlineSyncMu.Unlock()
	defer func() {
		offlineSyncMu.Lock()
		offlineSyncing = false
		offlineSyncMu.Unlock()
	}()

	type target struct {
		id     int
		cover  string
		banner string
	}
	targets := map[int]target{}
	for idx, grp := range groups {
		for _, a := range grp {
			if a.ID <= 0 {
				continue
			}
			if idx == 0 || len(a.DownloadedEps) > 0 || len(getDownloadedMap(a.Title)) > 0 {
				if _, exists := targets[a.ID]; !exists {
					targets[a.ID] = target{
						id:     a.ID,
						cover:  extractRawImageURL(a.Cover),
						banner: extractRawImageURL(a.Banner),
					}
				}
			}
		}
	}
	for _, id := range getConfig().LocalListIDs {
		if id > 0 {
			if _, exists := targets[id]; !exists {
				targets[id] = target{id: id}
			}
		}
	}

	for _, t := range targets {
		if ensureOfflineAnimeCached(t.id, t.cover, t.banner) {
			time.Sleep(1200 * time.Millisecond)
		}
	}
}

func getConfig() Config {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return cfg
}

func sanitizeName(name string) string {
	s := reInvalid.ReplaceAllString(name, " ")
	s = reSpaces.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	if s == "" {
		return "Unknown Anime"
	}
	return s
}

func jobKey(mediaID, ep int) string {
	return fmt.Sprintf("%d:%d", mediaID, ep)
}

func getDownloadedMap(title string) map[int]int64 {
	res := map[int]int64{}
	if title == "" {
		return res
	}
	c := getConfig()
	dir := filepath.Join(c.LibraryDir, sanitizeName(title))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return res
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".part") || !strings.HasSuffix(strings.ToLower(name), ".mp4") {
			continue
		}
		if m := reEpNum.FindStringSubmatch(name); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil {
				if info, err := e.Info(); err == nil {
					res[n] = info.Size()
				} else {
					res[n] = 1
				}
			}
		}
	}
	return res
}

func sortedKeys(m map[int]int64) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	return keys
}

func anilistGraphQL(query string, variables map[string]any) (map[string]any, error) {
	alCoolMu.RLock()
	cool := time.Now().Before(alCoolUntil)
	alCoolMu.RUnlock()
	if cool {
		return nil, fmt.Errorf("anilist cooldown (429)")
	}
	body, _ := json.Marshal(map[string]any{
		"query":     query,
		"variables": variables,
	})
	req, _ := http.NewRequest("POST", "https://graphql.anilist.co", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "fanime/1.0")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 {
		alCoolMu.Lock()
		alCoolUntil = time.Now().Add(65 * time.Second)
		alCoolMu.Unlock()
		log.Printf("AniList GraphQL HTTP 429 (cooling down 65s)")
		return nil, fmt.Errorf("anilist HTTP 429")
	}
	if resp.StatusCode >= 400 {
		log.Printf("AniList GraphQL HTTP %d", resp.StatusCode)
		return nil, fmt.Errorf("anilist HTTP %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func parseAniListMedia(m map[string]any, source string) AnimeSummary {
	id := int(m["id"].(float64))
	idMal := 0
	if v, ok := m["idMal"].(float64); ok {
		idMal = int(v)
	}
	titleObj, _ := m["title"].(map[string]any)
	title := ""
	for _, k := range []string{"english", "romaji", "userPreferred"} {
		if v, ok := titleObj[k].(string); ok && v != "" {
			title = v
			break
		}
	}
	if title == "" {
		title = fmt.Sprintf("Anime %d", id)
	}
	titleMu.Lock()
	titleCache[id] = title
	titleMu.Unlock()

	cover := ""
	if covObj, ok := m["coverImage"].(map[string]any); ok {
		if v, ok := covObj["large"].(string); ok {
			cover = v
		}
	}
	banner, _ := m["bannerImage"].(string)
	status, _ := m["status"].(string)
	totalEps := 0
	if v, ok := m["episodes"].(float64); ok {
		totalEps = int(v)
	}
	airedEps := totalEps
	if nextObj, ok := m["nextAiringEpisode"].(map[string]any); ok {
		if v, ok := nextObj["episode"].(float64); ok && int(v) > 1 {
			airedEps = int(v) - 1
		}
	}
	if airedEps == 0 && totalEps > 0 {
		airedEps = totalEps
	}
	studio := ""
	if stObj, ok := m["studios"].(map[string]any); ok {
		if nodes, ok := stObj["nodes"].([]any); ok && len(nodes) > 0 {
			if n0, ok := nodes[0].(map[string]any); ok {
				studio, _ = n0["name"].(string)
			}
		}
	}

	dlMap := getDownloadedMap(title)
	return AnimeSummary{
		ID:            id,
		IDMal:         idMal,
		Title:         title,
		Studio:        studio,
		Cover:         localImageURL(id, "cover", cover),
		Banner:        localImageURL(id, "banner", banner),
		Status:        status,
		Episodes:      totalEps,
		AiredEpisodes: airedEps,
		DownloadedEps: sortedKeys(dlMap),
		Source:        source,
	}
}

func fetchMyAniListCollection() []AnimeSummary {
	user := strings.TrimSpace(getConfig().AniListUser)
	if user == "" {
		return nil
	}
	q := `query ($user: String) {
		MediaListCollection(userName: $user, type: ANIME) {
			lists {
				status
				entries {
					media {
						id status episodes bannerImage
						nextAiringEpisode { episode }
						coverImage { large }
						title { english romaji userPreferred }
					}
				}
			}
		}
	}`
	raw, err := anilistGraphQL(q, map[string]any{"user": user})
	if err != nil {
		return nil
	}
	data, _ := raw["data"].(map[string]any)
	mlc, _ := data["MediaListCollection"].(map[string]any)
	lists, _ := mlc["lists"].([]any)
	var out []AnimeSummary
	for _, l := range lists {
		lm, _ := l.(map[string]any)
		st, _ := lm["status"].(string)
		if st != "CURRENT" && st != "PLANNING" {
			continue
		}
		entries, _ := lm["entries"].([]any)
		for _, e := range entries {
			em, _ := e.(map[string]any)
			if media, ok := em["media"].(map[string]any); ok {
				out = append(out, parseAniListMedia(media, strings.ToLower(st)))
			}
		}
	}
	return out
}

func isInLocalList(id int) bool {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	for _, x := range cfg.LocalListIDs {
		if x == id {
			return true
		}
	}
	return false
}

func isExcludedFromList(id int) bool {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	for _, x := range cfg.ExcludedListIDs {
		if x == id {
			return true
		}
	}
	return false
}

func isInMyList(id int) bool {
	if isExcludedFromList(id) {
		return false
	}
	if isInLocalList(id) {
		return true
	}
	listsMu.RLock()
	loaded := !listsAt.IsZero() || len(cachedMy) > 0
	if loaded {
		for _, a := range cachedMy {
			if a.ID == id {
				listsMu.RUnlock()
				return true
			}
		}
		listsMu.RUnlock()
		return false
	}
	listsMu.RUnlock()
	my, _, _ := getCachedLists(false)
	for _, a := range my {
		if a.ID == id {
			return true
		}
	}
	return false
}

func addToList(id int) {
	cfgMu.Lock()
	exists := false
	for _, x := range cfg.LocalListIDs {
		if x == id {
			exists = true
			break
		}
	}
	if !exists {
		cfg.LocalListIDs = append(cfg.LocalListIDs, id)
	}
	if len(cfg.ExcludedListIDs) > 0 {
		kept := cfg.ExcludedListIDs[:0]
		for _, x := range cfg.ExcludedListIDs {
			if x != id {
				kept = append(kept, x)
			}
		}
		cfg.ExcludedListIDs = kept
	}
	saveConfigLocked()
	cfgMu.Unlock()

	listsMu.RLock()
	inCached := false
	for _, a := range cachedMy {
		if a.ID == id {
			inCached = true
			break
		}
	}
	var found *AnimeSummary
	if !inCached {
		for _, grp := range [][]AnimeSummary{cachedToday, cachedWeek} {
			for _, a := range grp {
				if a.ID == id {
					c := a
					c.Source = "local"
					found = &c
					break
				}
			}
			if found != nil {
				break
			}
		}
	}
	listsMu.RUnlock()

	if !inCached && found == nil {
		detailMu.RLock()
		if dc, ok := detailCache[id]; ok {
			s := parseAniListMedia(dc.media, "local")
			found = &s
		}
		detailMu.RUnlock()
	}
	if !inCached && found == nil {
		if m, ok := loadOfflineDetail(id); ok {
			s := parseAniListMedia(m, "local")
			found = &s
		}
	}
	if !inCached && found == nil {
		if m, err := fetchAnimeDetail(id); err == nil {
			s := parseAniListMedia(m, "local")
			found = &s
		}
	}

	if found != nil {
		listsMu.Lock()
		already := false
		for _, a := range cachedMy {
			if a.ID == id {
				already = true
				break
			}
		}
		if !already {
			cachedMy = append(cachedMy, *found)
			saveListsCacheLocked()
		}
		listsMu.Unlock()
	}
}

func removeFromList(id int) {
	cfgMu.Lock()
	next := make([]int, 0, len(cfg.LocalListIDs))
	for _, x := range cfg.LocalListIDs {
		if x != id {
			next = append(next, x)
		}
	}
	cfg.LocalListIDs = next
	excluded := false
	for _, x := range cfg.ExcludedListIDs {
		if x == id {
			excluded = true
			break
		}
	}
	if !excluded {
		cfg.ExcludedListIDs = append(cfg.ExcludedListIDs, id)
	}
	saveConfigLocked()
	cfgMu.Unlock()

	listsMu.Lock()
	filtered := make([]AnimeSummary, 0, len(cachedMy))
	for _, a := range cachedMy {
		if a.ID != id {
			filtered = append(filtered, a)
		}
	}
	cachedMy = filtered
	saveListsCacheLocked()
	listsMu.Unlock()
}

func fetchCombinedMyList() []AnimeSummary {
	al := fetchMyAniListCollection()
	seen := map[int]bool{}
	out := make([]AnimeSummary, 0, len(al))
	for _, a := range al {
		if isExcludedFromList(a.ID) {
			continue
		}
		out = append(out, a)
		seen[a.ID] = true
	}
	cfgMu.RLock()
	localIDs := append([]int(nil), cfg.LocalListIDs...)
	cfgMu.RUnlock()
	for _, id := range localIDs {
		if seen[id] || isExcludedFromList(id) {
			continue
		}
		if m, err := fetchAnimeDetail(id); err == nil {
			out = append(out, parseAniListMedia(m, "local"))
			seen[id] = true
		}
	}
	return out
}

func fetchTopToday() []AnimeSummary {
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	end := start + 86400
	q := `query ($start: Int, $end: Int) {
		Page(perPage: 40) {
			airingSchedules(airingAt_greater: $start, airingAt_lesser: $end, sort: [TIME_DESC]) {
				episode
				media {
					id status episodes popularity bannerImage
					nextAiringEpisode { episode }
					coverImage { large }
					title { english romaji userPreferred }
				}
			}
		}
	}`
	res, err := anilistGraphQL(q, map[string]any{"start": start, "end": end})
	if err != nil {
		return nil
	}
	data, _ := res["data"].(map[string]any)
	page, _ := data["Page"].(map[string]any)
	scheds, _ := page["airingSchedules"].([]any)
	type scored struct {
		sum AnimeSummary
		pop int
	}
	seen := map[int]bool{}
	var items []scored
	for _, item := range scheds {
		s, ok := item.(map[string]any)
		if !ok {
			continue
		}
		m, ok := s["media"].(map[string]any)
		if !ok {
			continue
		}
		sum := parseAniListMedia(m, "today")
		if seen[sum.ID] {
			continue
		}
		seen[sum.ID] = true
		pop := 0
		if p, ok := m["popularity"].(float64); ok {
			pop = int(p)
		}
		items = append(items, scored{sum: sum, pop: pop})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].pop > items[j].pop })
	if len(items) > 10 {
		items = items[:10]
	}
	out := make([]AnimeSummary, 0, len(items))
	for _, it := range items {
		out = append(out, it.sum)
	}
	return out
}

func fetchTopTrending() []AnimeSummary {
	q := `query {
		Page(perPage: 10) {
			media(type: ANIME, status: RELEASING, sort: TRENDING_DESC) {
				id status episodes bannerImage
				nextAiringEpisode { episode }
				coverImage { large }
				title { english romaji userPreferred }
			}
		}
	}`
	res, err := anilistGraphQL(q, nil)
	if err != nil {
		return nil
	}
	data, _ := res["data"].(map[string]any)
	page, _ := data["Page"].(map[string]any)
	mediaList, _ := page["media"].([]any)
	var out []AnimeSummary
	for _, item := range mediaList {
		if m, ok := item.(map[string]any); ok {
			out = append(out, parseAniListMedia(m, "trending"))
		}
	}
	return out
}

type cachedDetail struct {
	media     map[string]any
	fetchedAt time.Time
}

func fetchAnimeDetail(id int) (map[string]any, error) {
	detailMu.RLock()
	if c, ok := detailCache[id]; ok && time.Since(c.fetchedAt) < 60*time.Minute {
		detailMu.RUnlock()
		return c.media, nil
	}
	detailMu.RUnlock()

	q := `query ($id: Int) {
		Media(id: $id, type: ANIME) {
			id idMal status episodes duration bannerImage description(asHtml: false)
			studios(isMain: true) { nodes { name } }
			nextAiringEpisode { episode }
			coverImage { large extraLarge }
			title { english romaji userPreferred }
		}
	}`
	res, err := anilistGraphQL(q, map[string]any{"id": id})
	if err != nil {
		detailMu.RLock()
		if c, ok := detailCache[id]; ok {
			detailMu.RUnlock()
			return c.media, nil
		}
		detailMu.RUnlock()
		if m, ok := loadOfflineDetail(id); ok {
			return m, nil
		}
		return nil, err
	}
	data, _ := res["data"].(map[string]any)
	media, ok := data["Media"].(map[string]any)
	if !ok {
		detailMu.RLock()
		if c, ok := detailCache[id]; ok {
			detailMu.RUnlock()
			return c.media, nil
		}
		detailMu.RUnlock()
		return nil, fmt.Errorf("anime not found")
	}
	detailMu.Lock()
	detailCache[id] = cachedDetail{media: media, fetchedAt: time.Now()}
	detailMu.Unlock()
	saveOfflineDetail(id, media)
	return media, nil
}

func enqueueJob(mediaID int, title string, ep int, prov string, tier int) bool {
	if title == "" {
		titleMu.RLock()
		title = titleCache[mediaID]
		titleMu.RUnlock()
	}
	if title != "" {
		dlMap := getDownloadedMap(title)
		if _, ok := dlMap[ep]; ok {
			return false
		}
	}
	dlMu.Lock()
	defer dlMu.Unlock()
	if activeJob != nil && activeJob.MediaID == mediaID && activeJob.Episode == ep {
		return false
	}
	for _, j := range queueJobs {
		if j.MediaID == mediaID && j.Episode == ep {
			return false
		}
	}
	// Automatic downloads do not ask again for an episode that was a placeholder.
	if last := recentMap[jobKey(mediaID, ep)]; tier > 0 && last != nil && last.Error == errPlaceholder {
		return false
	}
	if prov == "" {
		prov = "auto"
	}
	job := &DownloadJob{
		MediaID:  mediaID,
		Title:    title,
		Episode:  ep,
		Provider: prov,
		State:    "queued",
		Tier:     tier,
	}
	inserted := false
	for i, existing := range queueJobs {
		if tier < existing.Tier {
			queueJobs = append(queueJobs[:i], append([]*DownloadJob{job}, queueJobs[i:]...)...)
			inserted = true
			break
		}
	}
	if !inserted {
		queueJobs = append(queueJobs, job)
	}
	recentMap[jobKey(mediaID, ep)] = job
	select {
	case jobNotify <- struct{}{}:
	default:
	}
	return true
}

func runDownloadWorker() {
	for {
		dlMu.Lock()
		if len(queueJobs) == 0 {
			activeJob = nil
			dlMu.Unlock()
			<-jobNotify
			continue
		}
		job := queueJobs[0]
		queueJobs = queueJobs[1:]
		job.State = "fetching"
		activeJob = job
		dlMu.Unlock()

		executeDownload(job)
		recordDownloadHistory(job)
	}
}

func executeDownload(job *DownloadJob) {
	c := getConfig()
	titles := []string{}
	if m, err := fetchAnimeDetail(job.MediaID); err == nil {
		sum := parseAniListMedia(m, "")
		if job.Title == "" {
			job.Title = sum.Title
		}
		if tObj, ok := m["title"].(map[string]any); ok {
			for _, k := range []string{"english", "romaji", "userPreferred"} {
				if v, ok := tObj[k].(string); ok && v != "" {
					titles = append(titles, v)
				}
			}
		}
	}
	if job.Title == "" {
		job.Title = fmt.Sprintf("Anime %d", job.MediaID)
	}
	if len(titles) == 0 {
		titles = []string{job.Title}
	}
	safeTitle := sanitizeName(job.Title)
	targetDir := filepath.Join(c.LibraryDir, safeTitle)
	_ = os.MkdirAll(targetDir, 0o755)
	destPath := filepath.Join(targetDir, fmt.Sprintf("%s - Episode %02d.mp4", safeTitle, job.Episode))
	partPath := destPath + ".part"

	prov, url, hdrs, err := resolveMP4Direct(titles, job.Episode, job.Provider)
	if err != nil {
		dlMu.Lock()
		job.State = "error"
		job.Error = err.Error()
		dlMu.Unlock()
		return
	}

	dlMu.Lock()
	job.Provider = prov
	job.State = "downloading"
	dlMu.Unlock()

	var existingSize int64
	if st, err := os.Stat(partPath); err == nil {
		existingSize = st.Size()
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		dlMu.Lock()
		job.State = "error"
		job.Error = err.Error()
		dlMu.Unlock()
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	if existingSize > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", existingSize))
	}

	client := &http.Client{Timeout: 60 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		dlMu.Lock()
		job.State = "error"
		job.Error = err.Error()
		dlMu.Unlock()
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		dlMu.Lock()
		job.State = "error"
		job.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		dlMu.Unlock()
		return
	}

	var f *os.File
	if resp.StatusCode == http.StatusPartialContent && existingSize > 0 {
		f, err = os.OpenFile(partPath, os.O_RDWR|os.O_APPEND, 0o644)
	} else {
		existingSize = 0
		f, err = os.Create(partPath)
	}
	if err != nil {
		dlMu.Lock()
		job.State = "error"
		job.Error = err.Error()
		dlMu.Unlock()
		return
	}

	totalBytes := resp.ContentLength
	if totalBytes > 0 && resp.StatusCode == http.StatusPartialContent {
		totalBytes += existingSize
	}

	dlMu.Lock()
	job.DownloadedBytes = existingSize
	job.TotalBytes = totalBytes
	dlMu.Unlock()

	buf := make([]byte, 32*1024)
	downloaded := existingSize
	lastTick := time.Now()
	var bytesSinceTick int64
	playable := false

	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, wErr := f.Write(buf[:n]); wErr != nil {
				f.Close()
				dlMu.Lock()
				job.State = "error"
				job.Error = wErr.Error()
				dlMu.Unlock()
				return
			}
			downloaded += int64(n)
			bytesSinceTick += int64(n)

			// Rate limiting
			rateKBps := getConfig().RateLimitKBps
			if rateKBps > 0 {
				expected := time.Duration(float64(n) / (float64(rateKBps) * 1024.0) * float64(time.Second))
				if expected > 0 {
					time.Sleep(expected)
				}
			}

			now := time.Now()
			if now.Sub(lastTick) >= 500*time.Millisecond {
				if !playable && totalBytes >= minEpisodeSize {
					end := indexEnd(f)
					playable = end > 0 && downloaded > end
				}
				elapsed := now.Sub(lastTick).Seconds()
				speed := float64(bytesSinceTick) / elapsed
				pct := 0
				if totalBytes > 0 {
					pct = int(float64(downloaded) / float64(totalBytes) * 100)
					if pct > 100 {
						pct = 100
					}
				}
				dlMu.Lock()
				job.DownloadedBytes = downloaded
				job.SpeedBps = speed
				job.Percent = pct
				job.Playable = playable
				dlMu.Unlock()
				lastTick = now
				bytesSinceTick = 0
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			f.Close()
			dlMu.Lock()
			job.State = "error"
			job.Error = readErr.Error()
			dlMu.Unlock()
			return
		}
	}
	f.Close()

	if isPlaceholderClip(partPath) {
		_ = os.Remove(partPath)
		dlMu.Lock()
		job.State = "error"
		job.Error = errPlaceholder
		dlMu.Unlock()
		log.Printf("Rejected placeholder clip from %s: %s", prov, destPath)
		return
	}

	if err := os.Rename(partPath, destPath); err != nil {
		dlMu.Lock()
		job.State = "error"
		job.Error = err.Error()
		dlMu.Unlock()
		return
	}

	dlMu.Lock()
	job.DownloadedBytes = downloaded
	job.TotalBytes = downloaded
	job.Percent = 100
	job.SpeedBps = 0
	job.State = "done"
	dlMu.Unlock()
	log.Printf("Completed: %s", destPath)
	go ensureOfflineAnimeCached(job.MediaID, "", "")
}

func runAutoScheduler() {
	time.Sleep(10 * time.Second)
	checkedNonReleasing := map[int]bool{}
	for {
		c := getConfig()
		if c.AutoDlEnabled {
			myList, today, trending := getCachedLists(true)
			seen := map[int]bool{}
			for _, a := range myList {
				if seen[a.ID] {
					continue
				}
				seen[a.ID] = true
				isReleasing := strings.EqualFold(a.Status, "RELEASING")
				if !isReleasing {
					if checkedNonReleasing[a.ID] || len(a.DownloadedEps) > 0 {
						continue
					}
					checkedNonReleasing[a.ID] = true
				}
				if a.AiredEpisodes > 0 {
					startEp := a.AiredEpisodes - 29
					if startEp < 1 {
						startEp = 1
					}
					for ep := startEp; ep <= a.AiredEpisodes; ep++ {
						enqueueJob(a.ID, a.Title, ep, "auto", 1)
					}
				}
			}
			for _, a := range append(today, trending...) {
				if seen[a.ID] {
					continue
				}
				seen[a.ID] = true
				if a.AiredEpisodes >= 1 {
					enqueueJob(a.ID, a.Title, 1, "auto", 2)
				}
			}
		}
		interval := time.Duration(getConfig().AutoDlIntervalMin) * time.Minute
		if interval < time.Minute {
			interval = 30 * time.Minute
		}
		time.Sleep(interval)
	}
}

func fetchAndCacheSkipTimes(malID, ep int) map[string]any {
	key := fmt.Sprintf("%d:%d", malID, ep)
	skipMu.RLock()
	if cached, ok := skipCache[key]; ok {
		skipMu.RUnlock()
		return cached
	}
	skipMu.RUnlock()

	skipMu.Lock()
	if skipFetching[key] {
		skipMu.Unlock()
		return nil
	}
	skipFetching[key] = true
	skipMu.Unlock()

	defer func() {
		skipMu.Lock()
		delete(skipFetching, key)
		skipMu.Unlock()
	}()

	u := fmt.Sprintf("https://api.aniskip.com/v2/skip-times/%d/%d?types=op&types=ed&episodeLength=0", malID, ep)
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Get(u)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil
	}
	skipMu.Lock()
	skipCache[key] = out
	skipMu.Unlock()
	return out
}

func refreshDownloadedCounts(items []AnimeSummary) []AnimeSummary {
	out := make([]AnimeSummary, len(items))
	for i, it := range items {
		it.DownloadedEps = sortedKeys(getDownloadedMap(it.Title))
		it.Cover = localImageURL(it.ID, "cover", it.Cover)
		it.Banner = localImageURL(it.ID, "banner", it.Banner)
		out[i] = it
	}
	return out
}

func saveListsCacheLocked() {
	if data, err := json.Marshal(map[string]any{"my": cachedMy, "today": cachedToday, "week": cachedWeek}); err == nil {
		_ = os.WriteFile(listsCachePath, data, 0o644)
	}
}

func getCachedLists(force bool) ([]AnimeSummary, []AnimeSummary, []AnimeSummary) {
	listsMu.RLock()
	if !force && time.Since(listsAt) < 30*time.Minute && (len(cachedMy) > 0 || len(cachedToday) > 0 || len(cachedWeek) > 0) {
		my := refreshDownloadedCounts(cachedMy)
		td := refreshDownloadedCounts(cachedToday)
		wk := refreshDownloadedCounts(cachedWeek)
		listsMu.RUnlock()
		return my, td, wk
	}
	listsMu.RUnlock()

	my := fetchCombinedMyList()
	td := fetchTopToday()
	wk := fetchTopTrending()

	listsMu.Lock()
	if len(my) > 0 {
		cachedMy = my
	}
	if len(td) > 0 {
		cachedToday = td
	}
	if len(wk) > 0 {
		cachedWeek = wk
	}
	if len(my) > 0 || len(td) > 0 || len(wk) > 0 {
		listsAt = time.Now()
		saveListsCacheLocked()
	}
	if len(cachedMy) == 0 && len(cachedToday) == 0 && len(cachedWeek) == 0 {
		if raw, err := os.ReadFile(listsCachePath); err == nil {
			var disk struct {
				My    []AnimeSummary `json:"my"`
				Today []AnimeSummary `json:"today"`
				Week  []AnimeSummary `json:"week"`
			}
			if json.Unmarshal(raw, &disk) == nil {
				cachedMy, cachedToday, cachedWeek = disk.My, disk.Today, disk.Week
			}
		}
	}
	outMy := refreshDownloadedCounts(cachedMy)
	outTd := refreshDownloadedCounts(cachedToday)
	outWk := refreshDownloadedCounts(cachedWeek)
	listsMu.Unlock()
	go syncOfflineCache(outMy, outTd, outWk)
	return outMy, outTd, outWk
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	loadConfig()
	loadDownloadHistory()
	go runDownloadWorker()
	go runAutoScheduler()

	mux := http.NewServeMux()

	mux.HandleFunc("/logo.png", func(w http.ResponseWriter, r *http.Request) {
		data, err := staticFS.ReadFile("logo.png")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && !strings.HasPrefix(r.URL.Path, "/anime/") && r.URL.Path != "/search" && r.URL.Path != "/downloads" {
			http.NotFound(w, r)
			return
		}
		data, _ := staticFS.ReadFile("index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/api/image", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.URL.Query().Get("id"))
		kind := r.URL.Query().Get("kind")
		if kind != "banner" {
			kind = "cover"
		}
		rawURL := r.URL.Query().Get("url")
		if id > 0 {
			if data, ct, err := fetchAndSaveOfflineImage(id, kind, rawURL); err == nil && len(data) > 0 {
				w.Header().Set("Content-Type", ct)
				w.Header().Set("Cache-Control", "public, max-age=86400")
				_, _ = w.Write(data)
				return
			}
		}
		http.NotFound(w, r)
	})

	mux.HandleFunc("/api/disk", func(w http.ResponseWriter, r *http.Request) {
		var st syscall.Statfs_t
		dir := getConfig().LibraryDir
		_ = os.MkdirAll(dir, 0o755)
		if err := syscall.Statfs(dir, &st); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		total := uint64(st.Blocks) * uint64(st.Bsize)
		free := uint64(st.Bavail) * uint64(st.Bsize)
		freePct := 0
		if total > 0 {
			freePct = int((float64(free) / float64(total))*100.0 + 0.5)
		}
		writeJSON(w, map[string]any{
			"freeBytes":   free,
			"totalBytes":  total,
			"freePercent": freePct,
		})
	})

	mux.HandleFunc("/api/skip-times", func(w http.ResponseWriter, r *http.Request) {
		malID, _ := strconv.Atoi(r.URL.Query().Get("malId"))
		ep, _ := strconv.Atoi(r.URL.Query().Get("ep"))
		if malID <= 0 || ep <= 0 {
			writeJSON(w, map[string]any{"results": []any{}})
			return
		}
		out := fetchAndCacheSkipTimes(malID, ep)
		if out == nil {
			writeJSON(w, map[string]any{"results": []any{}})
			return
		}
		writeJSON(w, out)
	})

	mux.HandleFunc("/api/lists", func(w http.ResponseWriter, r *http.Request) {
		myList, today, trending := getCachedLists(false)
		writeJSON(w, map[string]any{
			"myList":   myList,
			"today":    today,
			"trending": trending,
		})
	})

	mux.HandleFunc("/api/list/add", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		var req struct{ ID int `json:"id"` }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID <= 0 {
			http.Error(w, "invalid id", 400)
			return
		}
		addToList(req.ID)
		go ensureOfflineAnimeCached(req.ID, "", "")
		writeJSON(w, map[string]any{"inList": true})
	})

	mux.HandleFunc("/api/list/remove", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		var req struct{ ID int `json:"id"` }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID <= 0 {
			http.Error(w, "invalid id", 400)
			return
		}
		removeFromList(req.ID)
		writeJSON(w, map[string]any{"inList": false})
	})

	mux.HandleFunc("/api/search", func(w http.ResponseWriter, r *http.Request) {
		qStr := strings.TrimSpace(r.URL.Query().Get("q"))
		if qStr == "" {
			writeJSON(w, map[string]any{"results": []AnimeSummary{}})
			return
		}
		gql := `query ($search: String) {
			Page(perPage: 24) {
				media(search: $search, type: ANIME, sort: POPULARITY_DESC) {
					id status episodes bannerImage
					nextAiringEpisode { episode }
					coverImage { large }
					title { english romaji userPreferred }
				}
			}
		}`
		res, err := anilistGraphQL(gql, map[string]any{"search": qStr})
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		data, _ := res["data"].(map[string]any)
		page, _ := data["Page"].(map[string]any)
		mediaList, _ := page["media"].([]any)
		var out []AnimeSummary
		for _, item := range mediaList {
			if m, ok := item.(map[string]any); ok {
				out = append(out, parseAniListMedia(m, "search"))
			}
		}
		writeJSON(w, map[string]any{"results": out})
	})

	mux.HandleFunc("/api/anime", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.URL.Query().Get("id"))
		if id <= 0 {
			http.Error(w, "invalid id", 400)
			return
		}
		var sum AnimeSummary
		desc := ""
		media, err := fetchAnimeDetail(id)
		if err == nil {
			sum = parseAniListMedia(media, "")
			desc, _ = media["description"].(string)
		} else {
			found := false
			listsMu.RLock()
			for _, list := range [][]AnimeSummary{cachedMy, cachedToday, cachedWeek} {
				for _, item := range list {
					if item.ID == id {
						sum = item
						found = true
						break
					}
				}
				if found {
					break
				}
			}
			listsMu.RUnlock()
			if !found {
				http.Error(w, err.Error(), 404)
				return
			}
		}
		maxEp := sum.AiredEpisodes
		if maxEp == 0 {
			maxEp = sum.Episodes
		}
		if maxEp == 0 {
			maxEp = 12
		}

		dlMap := getDownloadedMap(sum.Title)
		dlMu.RLock()
		var eps []EpisodeInfo
		for i := 1; i <= maxEp; i++ {
			sz, ok := dlMap[i]
			var jb *DownloadJob
			if j, exists := recentMap[jobKey(id, i)]; exists {
				copyJ := *j
				jb = &copyJ
			}
			eps = append(eps, EpisodeInfo{
				Number:      i,
				Downloaded:  ok,
				SizeBytes:   sz,
				DownloadJob: jb,
			})
			if ok && sum.IDMal > 0 {
				go fetchAndCacheSkipTimes(sum.IDMal, i)
			}
		}
		dlMu.RUnlock()

		writeJSON(w, map[string]any{
			"anime":       sum,
			"description": desc,
			"inList":      isInMyList(id),
			"episodes":    eps,
		})
	})

	mux.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		var req struct {
			MediaID  int    `json:"mediaId"`
			Title    string `json:"title"`
			Episodes []int  `json:"episodes"`
			Provider string `json:"provider"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		added := 0
		for _, ep := range req.Episodes {
			if ep > 0 && enqueueJob(req.MediaID, req.Title, ep, req.Provider, 0) {
				added++
			}
		}
		writeJSON(w, map[string]any{"queued": added})
	})

	mux.HandleFunc("/api/downloads", func(w http.ResponseWriter, r *http.Request) {
		dlMu.RLock()
		var act *DownloadJob
		if activeJob != nil {
			c := *activeJob
			act = &c
		}
		q := make([]DownloadJob, 0, len(queueJobs))
		for _, j := range queueJobs {
			q = append(q, *j)
		}
		dlMu.RUnlock()
		dlHistoryMu.Lock()
		hist := make([]DownloadHistoryItem, len(dlHistory))
		copy(hist, dlHistory)
		dlHistoryMu.Unlock()
		writeJSON(w, map[string]any{
			"active":  act,
			"queue":   q,
			"history": hist,
		})
	})

	mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(w, getConfig())
			return
		}
		if r.Method == http.MethodPost {
			var patch struct {
				AniListUser       *string `json:"aniListUser"`
				RateLimitKBps     *int    `json:"rateLimitKBps"`
				AutoDlEnabled     *bool   `json:"autoDlEnabled"`
				AutoDlIntervalMin *int    `json:"autoDlIntervalMin"`
			}
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			cfgMu.Lock()
			if patch.AniListUser != nil {
				cfg.AniListUser = strings.TrimSpace(*patch.AniListUser)
			}
			if patch.RateLimitKBps != nil {
				cfg.RateLimitKBps = *patch.RateLimitKBps
			}
			if patch.AutoDlEnabled != nil {
				cfg.AutoDlEnabled = *patch.AutoDlEnabled
			}
			if patch.AutoDlIntervalMin != nil && *patch.AutoDlIntervalMin >= 5 {
				cfg.AutoDlIntervalMin = *patch.AutoDlIntervalMin
			}
			saveConfigLocked()
			out := cfg
			cfgMu.Unlock()
			writeJSON(w, out)
			return
		}
		http.Error(w, "method not allowed", 405)
	})

	mux.HandleFunc("/video/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/video/"), "/")
		if len(parts) < 2 {
			http.NotFound(w, r)
			return
		}
		id, _ := strconv.Atoi(parts[0])
		ep, _ := strconv.Atoi(parts[1])
		title := r.URL.Query().Get("title")
		if title == "" {
			titleMu.RLock()
			title = titleCache[id]
			titleMu.RUnlock()
		}
		if title == "" {
			if m, err := fetchAnimeDetail(id); err == nil {
				title = parseAniListMedia(m, "").Title
			}
		}
		c := getConfig()
		safeTitle := sanitizeName(title)
		filePath := filepath.Join(c.LibraryDir, safeTitle, fmt.Sprintf("%s - Episode %02d.mp4", safeTitle, ep))
		f, err := os.Open(filePath)
		if err != nil {
			if !serveGrowing(w, r, id, ep, filePath+".part") {
				http.NotFound(w, r)
			}
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, st.Name(), st.ModTime(), f)
	})

	addRemoteRoutes(mux)

	log.Printf("fanime listening on :%s", defaultPort)
	log.Fatal(http.ListenAndServe(":"+defaultPort, mux))
}

