package main

import (
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	scraperClient = &http.Client{Timeout: 20 * time.Second}
	reNonAlnum    = regexp.MustCompile(`[^a-z0-9\s]+`)
	reAHSearch    = regexp.MustCompile(`(?s)<div class='similarimg'>.*?<a href='(anime\.php\?[^']+)'><img[^>]*alt='([^']*)'`)
	reAHEp        = regexp.MustCompile(`(?is)<a\b([^>]*\bid\s*=\s*["'][^"']+["'][^>]*)>[\s\S]*?<div[^>]*\bwatch2\b[^>]*>\s*(\d+(?:\.\d+)?)\s*</div>[\s\S]*?</a>`)
	reAHIdAttr    = regexp.MustCompile(`(?i)\bid\s*=\s*["']([^"']+)["']`)
	reAHVideo     = regexp.MustCompile(`(?is)<video\b[^>]*\bid\s*=\s*["']vid["'][^>]*>([\s\S]*?)</video\s*>`)
	reAHSource    = regexp.MustCompile(`(?is)<source\b[^>]*\bsrc\s*=\s*["']([^"']+)["']`)
	reAHToken     = regexp.MustCompile(`video\.mp4\?([a-f0-9]+)&([a-f0-9]+)`)

	reGGSearch = regexp.MustCompile(`(?s)<a href="(/series/[^"]+)" class="mse">.*?<h2>(.*?)</h2>`)
	reGGEp     = regexp.MustCompile(`(?s)<a href="([^"]+)" class="anm_det_pop">[\s\S]*?<strong>(.*?)</strong>`)
	reGGEpSlug = regexp.MustCompile(`-episode-(\d+)`)
	reGGTrail  = regexp.MustCompile(`(\d+)$`)
	reGGIframe = regexp.MustCompile(`(?s)<div id="subbed-Animegg"[^>]*>\s*<iframe src="(.*?)"`)
	reGGDubIfr = regexp.MustCompile(`(?s)<div id="dubbed-Animegg"[^>]*>\s*<iframe src="(.*?)"`)
	reGGVar    = regexp.MustCompile(`(?s)var\s+videoSources\s*=\s*(\[.*?\])`)
	reGGObj    = regexp.MustCompile(`\{.*?file:\s*"(.*?)".*?label:\s*"(.*?)".*?\}`)
)

func httpGetString(targetURL string, headers map[string]string) (string, error) {
	req, err := http.NewRequest("GET", targetURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := scraperClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, targetURL)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func normTitle(s string) string {
	s = strings.ToLower(html.UnescapeString(s))
	s = reNonAlnum.ReplaceAllString(s, " ")
	return strings.Join(strings.Fields(s), " ")
}

func titleScore(candidate string, targets []string) int {
	nc := normTitle(candidate)
	if nc == "" {
		return 0
	}
	best := 0
	for _, t := range targets {
		nt := normTitle(t)
		if nt == "" {
			continue
		}
		if nc == nt {
			return 100
		}
		cWords := strings.Fields(nc)
		tWords := strings.Fields(nt)
		matches := 0
		for _, tw := range tWords {
			for _, cw := range cWords {
				if tw == cw {
					matches++
					break
				}
			}
		}
		if len(tWords) > 0 {
			score := (matches * 80) / len(tWords)
			if len(cWords) > len(tWords) {
				score -= (len(cWords) - len(tWords)) * 3
			}
			if score > best {
				best = score
			}
		}
	}
	return best
}

func pickBestMatch(results []struct{ id, title string }, targets []string) string {
	bestID := ""
	bestScore := -1
	for _, r := range results {
		sc := titleScore(r.title, targets)
		if sc > bestScore {
			bestScore = sc
			bestID = r.id
		}
	}
	if bestScore >= 40 {
		return bestID
	}
	if len(results) > 0 {
		return results[0].id
	}
	return ""
}

func resolveAnimeHeaven(titles []string, ep int) (string, map[string]string, error) {
	base := "https://animeheaven.me"
	var results []struct{ id, title string }
	for _, q := range titles {
		q = strings.TrimSpace(q)
		if q == "" {
			continue
		}
		body, err := httpGetString(base+"/search.php?s="+url.QueryEscape(q), nil)
		if err != nil {
			continue
		}
		for _, m := range reAHSearch.FindAllStringSubmatch(body, -1) {
			id := strings.TrimPrefix(m[1], "anime.php?")
			title := html.UnescapeString(m[2])
			results = append(results, struct{ id, title string }{id, title})
		}
		if len(results) > 0 {
			break
		}
	}
	if len(results) == 0 {
		return "", nil, fmt.Errorf("animeheaven: no search results")
	}
	bestID := pickBestMatch(results, titles)
	epHTML, err := httpGetString(base+"/anime.php?"+bestID, nil)
	if err != nil {
		return "", nil, err
	}
	gateKey := ""
	for _, m := range reAHEp.FindAllStringSubmatch(epHTML, -1) {
		num, err := strconv.ParseFloat(m[2], 64)
		if err != nil || int(num) != ep {
			continue
		}
		if km := reAHIdAttr.FindStringSubmatch(m[1]); len(km) == 2 {
			gateKey = km[1]
			break
		}
	}
	if gateKey == "" {
		return "", nil, fmt.Errorf("animeheaven: episode %d not found", ep)
	}
	gateHTML, err := httpGetString(base+"/gate.php", map[string]string{
		"Cookie":  "key=" + gateKey,
		"Referer": base + "/anime.php",
	})
	if err != nil {
		return "", nil, err
	}
	var candidates []string
	searchHTML := gateHTML
	if vm := reAHVideo.FindStringSubmatch(gateHTML); len(vm) == 2 {
		searchHTML = vm[1]
	}
	for _, sm := range reAHSource.FindAllStringSubmatch(searchHTML, -1) {
		u := strings.ReplaceAll(sm[1], "&amp;", "&")
		low := strings.ToLower(u)
		if !strings.Contains(low, ".mp4") || strings.Contains(low, "&bot") || strings.Contains(low, "&error") {
			continue
		}
		candidates = append(candidates, u)
	}
	if len(candidates) == 0 && searchHTML != gateHTML {
		for _, sm := range reAHSource.FindAllStringSubmatch(gateHTML, -1) {
			u := strings.ReplaceAll(sm[1], "&amp;", "&")
			low := strings.ToLower(u)
			if !strings.Contains(low, ".mp4") || strings.Contains(low, "&bot") || strings.Contains(low, "&error") {
				continue
			}
			candidates = append(candidates, u)
		}
	}
	// Prefer candidates matching gateKey first
	var ordered []string
	for _, u := range candidates {
		if strings.Contains(u, gateKey) {
			ordered = append(ordered, u)
		}
	}
	for _, u := range candidates {
		if !strings.Contains(u, gateKey) {
			ordered = append(ordered, u)
		}
	}
	videoURL := ""
	log.Printf("AH ep=%d gateKey=%s ordered=%v", ep, gateKey, ordered)
	for _, u := range ordered {
		req, err := http.NewRequest("HEAD", u, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
		req.Header.Set("Referer", base+"/")
		resp, err := scraperClient.Do(req)
		if err != nil {
			continue
		}
		cl := resp.ContentLength
		log.Printf("AH HEAD %s -> status=%d cl=%d", u, resp.StatusCode, cl)
		resp.Body.Close()
		if resp.StatusCode < 400 && cl != placeholderSize && cl > 5*1024*1024 {
			videoURL = u
			break
		}
	}
	if videoURL == "" && len(ordered) > 0 {
		videoURL = ordered[0]
	}
	if videoURL == "" {
		if tm := reAHToken.FindStringSubmatch(gateHTML); len(tm) == 3 {
			videoURL = fmt.Sprintf("https://ax.animeheaven.me/video.mp4?%s&%s", tm[1], tm[2])
		}
	}
	if videoURL == "" {
		return "", nil, fmt.Errorf("animeheaven: mp4 url not found")
	}
	return videoURL, map[string]string{"Referer": base + "/", "User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"}, nil
}

func resolveAnimeGG(titles []string, ep int) (string, map[string]string, error) {
	base := "https://www.animegg.org"
	var results []struct{ id, title string }
	for _, q := range titles {
		q = strings.TrimSpace(q)
		if q == "" {
			continue
		}
		body, err := httpGetString(base+"/search/?q="+url.QueryEscape(q), nil)
		if err != nil {
			continue
		}
		for _, m := range reGGSearch.FindAllStringSubmatch(body, -1) {
			id := strings.TrimPrefix(m[1], "/series/")
			title := strings.TrimSpace(html.UnescapeString(m[2]))
			results = append(results, struct{ id, title string }{id, title})
		}
		if len(results) > 0 {
			break
		}
	}
	if len(results) == 0 {
		return "", nil, fmt.Errorf("animegg: no search results")
	}
	bestID := pickBestMatch(results, titles)
	seriesHTML, err := httpGetString(base+"/series/"+bestID, nil)
	if err != nil {
		return "", nil, err
	}
	epHref := ""
	for _, m := range reGGEp.FindAllStringSubmatch(seriesHTML, -1) {
		num := 0
		if sm := reGGEpSlug.FindStringSubmatch(m[1]); len(sm) == 2 {
			num, _ = strconv.Atoi(sm[1])
		} else if tm := reGGTrail.FindStringSubmatch(strings.TrimSpace(m[2])); len(tm) == 2 {
			num, _ = strconv.Atoi(tm[1])
		}
		if num == ep {
			epHref = m[1]
			break
		}
	}
	if epHref == "" {
		return "", nil, fmt.Errorf("animegg: episode %d not found", ep)
	}
	epHTML, err := httpGetString(base+epHref, nil)
	if err != nil {
		return "", nil, err
	}
	ifr := reGGIframe.FindStringSubmatch(epHTML)
	if len(ifr) < 2 {
		ifr = reGGDubIfr.FindStringSubmatch(epHTML)
	}
	if len(ifr) < 2 {
		return "", nil, fmt.Errorf("animegg: embed iframe not found")
	}
	embedHTML, err := httpGetString(base+ifr[1], nil)
	if err != nil {
		return "", nil, err
	}
	vm := reGGVar.FindStringSubmatch(embedHTML)
	if len(vm) < 2 {
		return "", nil, fmt.Errorf("animegg: videoSources not found")
	}
	bestFile := ""
	bestQ := -1
	for _, om := range reGGObj.FindAllStringSubmatch(vm[1], -1) {
		q, _ := strconv.Atoi(strings.TrimSuffix(om[2], "p"))
		if q >= bestQ {
			bestQ = q
			bestFile = om[1]
		}
	}
	if bestFile == "" {
		return "", nil, fmt.Errorf("animegg: no mp4 file parsed")
	}
	if strings.HasPrefix(bestFile, "/") {
		bestFile = base + bestFile
	}
	return bestFile, map[string]string{"Referer": base}, nil
}

func resolveMP4Direct(titles []string, ep int, provChoice string) (string, string, map[string]string, error) {
	provs := getConfig().Providers
	if provChoice != "" && provChoice != "auto" {
		provs = []string{provChoice}
	}
	var lastErr error
	for _, p := range provs {
		var u string
		var hdrs map[string]string
		var err error
		switch p {
		case "animeheaven":
			u, hdrs, err = resolveAnimeHeaven(titles, ep)
		case "animegg":
			u, hdrs, err = resolveAnimeGG(titles, ep)
		default:
			err = fmt.Errorf("unknown provider %s", p)
		}
		if err == nil && u != "" {
			return p, u, hdrs, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no source found")
	}
	return "", "", nil, lastErr
}

