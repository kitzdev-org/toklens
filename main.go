// Toklens — TikTok content research SaaS on top of Panggil.net.
package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	catProfile    = "abd29b623e43d531f92e5a19"
	catVideos     = "cc531ecca376777ffdad1a75"
	catSearch     = "7d44142aab9720f142bdd894"
	catVideo      = "a85c1db7fdd34ba00d4a1190"
	catTranscript = "75b606029c8686bc76d06889"
	catComments   = "e8722d2f7dddafbb9e4926d9"
)

var panggilKey = os.Getenv("PANGGIL_KEY")

var errLimited = errors.New("quota")

// limited is returned when Panggil's free social quota (20 lookups/hour/account,
// shared across all free TikTok ops) is used up.
type limited struct{ retry int }

func (l limited) Error() string { return "quota" }

// needConfirm is returned when the free quota is gone and a paid lookup must be
// shown to the user with its price before it is allowed to run.
type needConfirm struct {
	EstimateIDR float64
	ResetsAt    string
}

func (n needConfirm) Error() string { return "confirm" }

// ---------- store ----------

type User struct {
	Email string `json:"email"`
	Salt  string `json:"salt"`
	Hash  string `json:"hash"`
}

type Note struct {
	Email   string `json:"email"`
	VideoID string `json:"videoId"`
	Topic   string `json:"topic,omitempty"`
	Note    string `json:"note"`
	At      string `json:"at"`
}

type Store struct {
	mu       sync.Mutex
	path     string
	Users    map[string]*User           `json:"users"`
	Notes    []Note                     `json:"notes"`
	Sessions map[string]string          `json:"sessions"`
	Cache    map[string]json.RawMessage `json:"cache"`
}

func loadStore() *Store {
	dir := os.Getenv("DATA_DIR")
	if dir == "" {
		dir = "/data"
	}
	s := &Store{path: filepath.Join(dir, "toklens.json")}
	s.Users = map[string]*User{}
	s.Sessions = map[string]string{}
	s.Cache = map[string]json.RawMessage{}
	b, err := os.ReadFile(s.path)
	if err == nil {
		if err := json.Unmarshal(b, s); err != nil {
			log.Printf("store: bad json, starting empty: %v", err)
		}
	}
	if s.Users == nil {
		s.Users = map[string]*User{}
	}
	if s.Sessions == nil {
		s.Sessions = map[string]string{}
	}
	if s.Cache == nil {
		s.Cache = map[string]json.RawMessage{}
	}
	os.MkdirAll(dir, 0o755)
	return s
}

func (s *Store) save() {
	b, _ := json.Marshal(s)
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		os.Rename(tmp, s.path)
	}
}

// ---------- panggil ----------

type panggil struct {
	mu  sync.Mutex
	key string
	hc  *http.Client
}

func (p *panggil) post(path string, body any, hdr map[string]string) (int, map[string]any, error) {
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", "https://panggil.net/v1/"+path, strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+p.key)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := p.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if out == nil {
		return resp.StatusCode, map[string]any{"error": "upstream_unreadable"}, nil
	}
	return resp.StatusCode, out, nil
}

// run quotes a catalog item and executes it with a hard Rp0 cap.
func (p *panggil) run(catID string, body map[string]any, paid bool, confirm float64) (json.RawMessage, error) {
	in := map[string]any{"id": catID, "input": map[string]any{"body": body}, "maxChargeIdr": 0}
	var maxCharge float64
	st, q, err := p.post("catalog/quote", in, nil)
	if err != nil {
		return nil, err
	}
	ticket, _ := q["ticket"].(string)
	if st == 429 || st == 409 {
		retry, _ := q["retryAfterSeconds"].(float64)
		resets := time.Now().Add(time.Duration(retry) * time.Second).UTC().Format("15:04 UTC")
		if !paid {
			return nil, limited{int(retry)}
		}
		// Paid path: quote first to learn the exact price, never run blind.
		in["billing"] = "paid"
		delete(in, "maxChargeIdr")
		st, q, err = p.post("catalog/quote", in, nil)
		if err != nil {
			return nil, err
		}
		if st == 422 {
			req, _ := q["requiredIdr"].(float64)
			return nil, needConfirm{EstimateIDR: req, ResetsAt: resets}
		}
		if st != 200 {
			return nil, errors.New("offer rejected")
		}
		est, _ := q["maxChargeIdr"].(float64)
		if est <= 0 || confirm+0.01 < est {
			return nil, needConfirm{EstimateIDR: est, ResetsAt: resets}
		}
		maxCharge = est
		ticket, _ = q["ticket"].(string)
		if ticket == "" {
			return nil, errors.New("offer rejected")
		}
	} else if st != 200 || ticket == "" {
		return nil, errors.New("offer rejected")
	}
	chargeHdr := "0"
	if maxCharge > 0 {
		chargeHdr = strconv.FormatFloat(maxCharge, 'f', 2, 64)
	}
	key := randHex(16)
	st, r, err := p.post("query", map[string]any{"op": "catalog.run", "ticket": ticket}, map[string]string{
		"Idempotency-Key":  key,
		"X-Max-Charge-Idr": chargeHdr,
		"Prefer":           "wait=10",
	})
	if err != nil {
		return nil, err
	}
	for i := 0; i < 20 && (st == 202 || st == 409); i++ {
		time.Sleep(time.Duration(1+i) * time.Second)
		st, r, err = p.post("query", map[string]any{"op": "catalog.run", "ticket": ticket}, map[string]string{
			"Idempotency-Key":  key,
			"X-Max-Charge-Idr": chargeHdr,
			"Prefer":           "wait=10",
		})
		if err != nil {
			return nil, err
		}
	}
	if st == 429 {
		return nil, errLimited
	}
	if st != 200 {
		return nil, errors.New("fetch failed")
	}
	data, _ := r["data"].([]any)
	if len(data) == 0 {
		return nil, errors.New("no data")
	}
	first, _ := data[0].(map[string]any)
	if _, ok := first["error"]; ok {
		return nil, errors.New("no data")
	}
	out, _ := json.Marshal(first["output"])
	return out, nil
}

// estimate quotes a paid lookup without running it, so the UI can show the price.
func (p *panggil) estimate(catID string, body map[string]any) float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, q, err := p.post("catalog/quote", map[string]any{
		"id": catID, "input": map[string]any{"body": body}, "billing": "paid",
	}, nil)
	if err != nil {
		return 0
	}
	mc, _ := q["maxChargeIdr"].(float64)
	if mc == 0 {
		mc, _ = q["requiredIdr"].(float64)
	}
	return mc
}

// cached runs lookups through the store so the same query is only fetched once.
func (s *Store) cached(p *panggil, key string, catID string, body map[string]any, paid bool, confirm float64) (json.RawMessage, error) {
	s.mu.Lock()
	if v, ok := s.Cache[key]; ok {
		s.mu.Unlock()
		return v, nil
	}
	s.mu.Unlock()
	p.mu.Lock()
	out, err := p.run(catID, body, paid, confirm)
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.Cache[key] = out
	s.save()
	s.mu.Unlock()
	return out, nil
}

// paidOpts reads ?paid=1&confirm=<idr>. Paid lookups require a signed-in user.
func (s *Store) paidOpts(w http.ResponseWriter, r *http.Request) (bool, float64, bool) {
	if r.URL.Query().Get("paid") != "1" {
		return false, 0, true
	}
	if s.sessionUser(r) == "" {
		writeJSON(w, 401, map[string]string{"error": "log in to use paid lookups"})
		return false, 0, false
	}
	c, _ := strconv.ParseFloat(r.URL.Query().Get("confirm"), 64)
	return true, c, true
}

// ---------- auth ----------

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func hashPw(pw, salt string) string {
	k, _ := pbkdf2.Key(sha256.New, pw, []byte(salt), 200_000, 32)
	return hex.EncodeToString(k)
}

func (s *Store) sessionUser(r *http.Request) string {
	c, err := r.Cookie("tl_session")
	if err != nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Sessions[c.Value]
}

func writeFail(w http.ResponseWriter, err error, msg string) {
	var nc needConfirm
	if errors.As(err, &nc) {
		writeJSON(w, 402, map[string]any{
			"error":       "free lookups are used up for now. This paid lookup costs Rp" + ftoa(nc.EstimateIDR) + " — confirm to run it.",
			"estimateIdr": nc.EstimateIDR,
			"resetsAt":    nc.ResetsAt,
			"confirm":     "add &confirm=" + ftoa(nc.EstimateIDR) + " to approve this charge",
		})
		return
	}
	var l limited
	if errors.As(err, &l) {
		msg := "free lookups are rate-limited right now — the free quota is 20 per hour and resets at " + time.Now().Add(time.Duration(l.retry)*time.Second).UTC().Format("15:04") + " UTC."
		if os.Getenv("PAID_FALLBACK") != "1" {
			msg += " Cached results still work."
		}
		writeJSON(w, 429, map[string]string{"error": msg, "retryAfterSeconds": strconv.Itoa(l.retry)})
		return
	}
	writeJSON(w, 404, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (s *Store) handleAuth(w http.ResponseWriter, r *http.Request) {
	var in struct{ Email, Password string }
	if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in) != nil {
		writeJSON(w, 400, map[string]string{"error": "bad request"})
		return
	}
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	if len(in.Email) < 3 || !strings.Contains(in.Email, "@") || len(in.Password) < 8 {
		writeJSON(w, 400, map[string]string{"error": "email and 8+ char password required"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.Users[in.Email]
	switch r.URL.Path {
	case "/api/signup":
		if u != nil {
			writeJSON(w, 409, map[string]string{"error": "account exists"})
			return
		}
		salt := randHex(16)
		s.Users[in.Email] = &User{Email: in.Email, Salt: salt, Hash: hashPw(in.Password, salt)}
	case "/api/login":
		if u == nil || subtle.ConstantTimeCompare([]byte(u.Hash), []byte(hashPw(in.Password, u.Salt))) != 1 {
			writeJSON(w, 401, map[string]string{"error": "wrong email or password"})
			return
		}
	default:
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	tok := randHex(24)
	s.Sessions[tok] = in.Email
	s.save()
	http.SetCookie(w, &http.Cookie{Name: "tl_session", Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 30 * 86400, Secure: true})
	writeJSON(w, 200, map[string]string{"email": in.Email})
}

// ---------- content ----------

type Video struct {
	ID        string  `json:"id"`
	URL       string  `json:"url"`
	Text      string  `json:"text"`
	Likes     float64 `json:"likes"`
	Comments  float64 `json:"comments"`
	Shares    float64 `json:"shares"`
	Views     float64 `json:"views"`
	Duration  float64 `json:"durationSeconds"`
	PostedAt  string  `json:"postedAt"`
	Thumbnail string  `json:"thumbnailUrl"`
	Author    struct {
		Handle      string `json:"handle"`
		DisplayName string `json:"displayName"`
	} `json:"author"`
}

func num(m map[string]any, k string) float64 {
	v, _ := m[k].(float64)
	return v
}

func (s *Store) handleSearch(p *panggil, w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || len(q) > 200 {
		writeJSON(w, 400, map[string]string{"error": "query required"})
		return
	}
	body := map[string]any{"query": q, "limit": 20}
	if v := r.URL.Query().Get("postedWithin"); v != "" {
		body["postedWithin"] = v
	}
	if v := r.URL.Query().Get("sortBy"); v != "" {
		body["sortBy"] = v
	}
	b, _ := json.Marshal(body)
	paid, confirm, ok := s.paidOpts(w, r)
	if !ok {
		return
	}
	raw, err := s.cached(p, "search:"+string(b), catSearch, body, paid, confirm)
	if err != nil {
		writeFail(w, err, "could not load results, try again")
		return
	}
	writeJSON(w, 200, raw)
}

func (s *Store) handleProfile(p *panggil, w http.ResponseWriter, r *http.Request) {
	h := strings.TrimSpace(r.URL.Query().Get("handle"))
	if h == "" || len(h) > 200 {
		writeJSON(w, 400, map[string]string{"error": "handle required"})
		return
	}
	paid, confirm, ok := s.paidOpts(w, r)
	if !ok {
		return
	}
	raw, err := s.cached(p, "profile:"+h, catProfile, map[string]any{"handle": h}, paid, confirm)
	if err != nil {
		writeFail(w, err, "profile not found")
		return
	}
	vraw, verr := s.cached(p, "videos:"+h, catVideos, map[string]any{"handle": h, "limit": 10}, paid, confirm)
	out := map[string]any{"profile": raw}
	if verr == nil {
		out["videos"] = vraw
	}
	writeJSON(w, 200, out)
}

func (s *Store) handleVideo(p *panggil, w http.ResponseWriter, r *http.Request) {
	u := strings.TrimSpace(r.URL.Query().Get("url"))
	if len(u) < 15 || len(u) > 500 || !strings.Contains(u, "tiktok.com") {
		writeJSON(w, 400, map[string]string{"error": "tiktok video url required"})
		return
	}
	out := map[string]any{}
	paid, confirm, ok := s.paidOpts(w, r)
	if !ok {
		return
	}
	if paid {
		// Quote all three parts up front so the user approves one total.
		total := 0.0
		parts := []struct {
			key, cat string
			body     map[string]any
		}{
			{"video:" + u, catVideo, map[string]any{"video": u}},
			{"transcript:" + u, catTranscript, map[string]any{"video": u}},
			{"comments:" + u, catComments, map[string]any{"video": u}},
		}
		s.mu.Lock()
		for _, pt := range parts {
			if _, hit := s.Cache[pt.key]; !hit {
				s.mu.Unlock()
				total += p.estimate(pt.cat, pt.body)
				s.mu.Lock()
			}
		}
		s.mu.Unlock()
		if total > 0 && confirm+0.01 < total {
			writeFail(w, needConfirm{EstimateIDR: total}, "")
			return
		}
	}
	video, err := s.cached(p, "video:"+u, catVideo, map[string]any{"video": u}, paid, confirm)
	if err != nil {
		writeFail(w, err, "video not found")
		return
	}
	out["video"] = video
	if tr, err := s.cached(p, "transcript:"+u, catTranscript, map[string]any{"video": u}, paid, confirm); err == nil {
		out["transcript"] = tr
	}
	if cs, err := s.cached(p, "comments:"+u, catComments, map[string]any{"video": u}, paid, confirm); err == nil {
		out["comments"] = cs
	}
	writeJSON(w, 200, out)
}

// handleLessons turns the last searched topic into a plain-language content brief.
func (s *Store) handleLessons(p *panggil, w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || len(q) > 200 {
		writeJSON(w, 400, map[string]string{"error": "query required"})
		return
	}
	body := map[string]any{"query": q, "limit": 20, "sortBy": "most-liked"}
	paid, confirm, ok := s.paidOpts(w, r)
	if !ok {
		return
	}
	raw, err := s.cached(p, "search:"+mustJSON(body), catSearch, body, paid, confirm)
	if err != nil {
		writeFail(w, err, "could not load results")
		return
	}
	var parsed struct {
		Videos []Video `json:"videos"`
	}
	json.Unmarshal(raw, &parsed)
	writeJSON(w, 200, analyze(q, parsed.Videos))
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

type Lesson struct {
	Topic         string             `json:"topic"`
	SampleSize    int                `json:"sampleSize"`
	MedianViews   float64            `json:"medianViews"`
	MedianEngage  float64            `json:"medianEngagementPct"`
	BestHours     []string           `json:"bestHours"`
	TopHashtags   []map[string]any   `json:"topHashtags"`
	TopWords      []map[string]any   `json:"topWords"`
	LengthByViews map[string]float64 `json:"avgDurationByOutcome"`
	Hooks         []string           `json:"hooks"`
	Brief         []string           `json:"brief"`
}

func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	sort.Float64s(xs)
	return xs[len(xs)/2]
}

func engagePct(v Video) float64 {
	if v.Views == 0 {
		return 0
	}
	return (v.Likes + v.Comments + v.Shares) / v.Views * 100
}

func analyze(topic string, vids []Video) Lesson {
	l := Lesson{Topic: topic, SampleSize: len(vids)}
	if len(vids) == 0 {
		return l
	}
	stop := map[string]bool{"the": true, "and": true, "you": true, "this": true, "that": true, "for": true, "with": true, "your": true, "have": true, "just": true, "are": true, "was": true, "but": true, "not": true, "youre": true, "its": true, "about": true, "how": true, "what": true, "when": true, "from": true, "they": true, "will": true, "cant": true, "did": true, "all": true, "her": true, "his": true, "she": true, "him": true, "like": true}
	var views, eng []float64
	tags := map[string]int{}
	words := map[string]int{}
	hours := map[int][]float64{}
	var durShort, durLong []float64
	for _, v := range vids {
		views = append(views, v.Views)
		eng = append(eng, engagePct(v))
		if t, err := time.Parse(time.RFC3339, v.PostedAt); err == nil {
			h := t.UTC().Hour()
			hours[h] = append(hours[h], v.Views)
		}
		for _, w := range strings.Fields(strings.ToLower(v.Text)) {
			w = strings.Trim(w, ".,!?…\"'()[]#")
			if len(w) < 4 || stop[w] {
				continue
			}
			if strings.HasPrefix(w, "#") || (strings.Contains(v.Text, "#"+w)) {
				tags["#"+w]++
			}
			words[w]++
		}
		for _, raw := range strings.Fields(v.Text) {
			if strings.HasPrefix(raw, "#") && len(raw) > 2 {
				tags[strings.ToLower(strings.Trim(raw, ".,!?…"))]++
			}
		}
		if v.Duration <= 30 {
			durShort = append(durShort, v.Views)
		} else {
			durLong = append(durLong, v.Views)
		}
		if len(l.Hooks) < 5 {
			first := strings.SplitN(v.Text, ".", 2)[0]
			if r := []rune(first); len(r) > 90 {
				first = string(r[:90]) + "…"
			}
			if strings.TrimSpace(first) != "" {
				l.Hooks = append(l.Hooks, first+"  — @"+v.Author.Handle+" ("+itoa(int(v.Views))+" views)")
			}
		}
	}
	l.MedianViews = median(views)
	l.MedianEngage = median(eng)
	type pair struct {
		k string
		n int
	}
	rank := func(m map[string]int, k int) []map[string]any {
		ps := make([]pair, 0, len(m))
		for key, n := range m {
			ps = append(ps, pair{key, n})
		}
		sort.Slice(ps, func(i, j int) bool { return ps[i].n > ps[j].n })
		if len(ps) > k {
			ps = ps[:k]
		}
		out := make([]map[string]any, 0, len(ps))
		for _, p := range ps {
			out = append(out, map[string]any{"value": p.k, "count": p.n})
		}
		return out
	}
	l.TopHashtags = rank(tags, 10)
	l.TopWords = rank(words, 12)
	type hp struct {
		h int
		v float64
	}
	var hs []hp
	for h, vs := range hours {
		hs = append(hs, hp{h, median(vs)})
	}
	sort.Slice(hs, func(i, j int) bool { return hs[i].v > hs[j].v })
	for i, x := range hs {
		if i == 3 {
			break
		}
		l.BestHours = append(l.BestHours, time.Date(2026, 1, 1, x.h, 0, 0, 0, time.UTC).Format("15:04")+" UTC")
	}
	l.LengthByViews = map[string]float64{"under30s": median(durShort), "over30s": median(durLong)}
	// brief
	b := []string{}
	b = append(b, "Median video in this topic: "+itoa(int(l.MedianViews))+" views, "+ftoa(l.MedianEngage)+"% engagement.")
	if len(durShort) > 0 && len(durLong) > 0 {
		if median(durShort) > median(durLong) {
			b = append(b, "Short videos (≤30s) reach more people here — keep it tight.")
		} else {
			b = append(b, "Longer videos (>30s) win in this niche — depth beats speed.")
		}
	}
	if len(l.TopHashtags) > 0 {
		names := []string{}
		for _, t := range l.TopHashtags[:min(4, len(l.TopHashtags))] {
			names = append(names, t["value"].(string))
		}
		b = append(b, "Hashtags that recur: "+strings.Join(names, " ")+".")
	}
	if len(l.TopWords) > 0 {
		names := []string{}
		for _, t := range l.TopWords[:min(6, len(l.TopWords))] {
			names = append(names, t["value"].(string))
		}
		b = append(b, "Words the audience sees most: "+strings.Join(names, ", ")+".")
	}
	if len(l.Hooks) > 0 {
		b = append(b, "Open with the promise in the first 3 seconds — see the top hooks below and rewrite them in your own words.")
	}
	l.Brief = b
	return l
}

func itoa(n int) string     { return strconv.Itoa(n) }
func ftoa(f float64) string { return strconv.FormatFloat(math.Round(f*10)/10, 'f', -1, 64) }

// ---------- notes ----------

func (s *Store) handleNotes(w http.ResponseWriter, r *http.Request) {
	email := s.sessionUser(r)
	if email == "" {
		writeJSON(w, 401, map[string]string{"error": "login required"})
		return
	}
	switch r.Method {
	case "GET":
		out := []Note{}
		s.mu.Lock()
		for _, n := range s.Notes {
			if n.Email == email {
				out = append(out, n)
			}
		}
		s.mu.Unlock()
		writeJSON(w, 200, out)
	case "POST":
		var n Note
		if json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&n) != nil || strings.TrimSpace(n.Note) == "" || n.VideoID == "" {
			writeJSON(w, 400, map[string]string{"error": "videoId and note required"})
			return
		}
		n.Email = email
		n.At = time.Now().UTC().Format(time.RFC3339)
		s.mu.Lock()
		s.Notes = append(s.Notes, n)
		s.save()
		s.mu.Unlock()
		writeJSON(w, 200, n)
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

// ---------- main ----------

func main() {
	if panggilKey == "" {
		log.Fatal("PANGGIL_KEY is required")
	}
	s := loadStore()
	p := &panggil{key: panggilKey, hc: &http.Client{Timeout: 60 * time.Second}}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("/api/signup", s.handleAuth)
	mux.HandleFunc("/api/login", s.handleAuth)
	mux.HandleFunc("/api/logout", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("tl_session"); err == nil {
			s.mu.Lock()
			delete(s.Sessions, c.Value)
			s.save()
			s.mu.Unlock()
		}
		http.SetCookie(w, &http.Cookie{Name: "tl_session", Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true})
		writeJSON(w, 200, map[string]string{"ok": "bye"})
	})
	mux.HandleFunc("/api/me", func(w http.ResponseWriter, r *http.Request) {
		if e := s.sessionUser(r); e != "" {
			writeJSON(w, 200, map[string]string{"email": e})
			return
		}
		writeJSON(w, 401, map[string]string{"error": "not logged in"})
	})
	mux.HandleFunc("/api/search", func(w http.ResponseWriter, r *http.Request) { s.handleSearch(p, w, r) })
	mux.HandleFunc("/api/profile", func(w http.ResponseWriter, r *http.Request) { s.handleProfile(p, w, r) })
	mux.HandleFunc("/api/video", func(w http.ResponseWriter, r *http.Request) { s.handleVideo(p, w, r) })
	mux.HandleFunc("/api/lessons", func(w http.ResponseWriter, r *http.Request) { s.handleLessons(p, w, r) })
	mux.HandleFunc("/api/notes", s.handleNotes)
	mux.Handle("/", http.FileServer(http.Dir("web")))

	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	log.Printf("toklens listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}
