package threads

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"rest-api/internal/downloader"
)

const (
	defaultAppID   = "238260118697367"
	defaultASBDID  = "129477"
	defaultDocPost = "5587632691339264"
	defaultUA      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/128.0.0.0 Safari/537.36"
	crawlerUA      = "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"
	alphabet       = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	maxBody        = 8 << 20
	graphqlHosts   = "https://www.threads.com/api/graphql|https://www.threads.net/api/graphql"
	blobWindow     = 200_000
)

var postRe = regexp.MustCompile(`(?i)/post/([A-Za-z0-9_-]+)`)

var shareRe = regexp.MustCompile(`(?i)/share/([A-Za-z0-9_-]+)`)

type Config struct {
	Timeout    time.Duration
	UserAgent  string
	HTTPClient *http.Client
	Cookie     string
	HTTPProxy  string
}

type Provider struct {
	userAgent string
	client    *http.Client
	cookie    string
}

type mediaItem struct {
	kind  string
	url   string
	thumb string
}

type post struct {
	code     string
	caption  string
	username string
	fullName string
	media    []mediaItem
}

var _ downloader.Provider = (*Provider)(nil)

var _ downloader.URLMatcher = (*Provider)(nil)

func New() *Provider { return NewWithConfig(Config{}) }

func NewWithConfig(cfg Config) *Provider {
	if cfg.UserAgent == "" {
		cfg.UserAgent = defaultUA
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 25 * time.Second
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: cfg.Timeout}
		if cfg.HTTPProxy != "" {
			if pu, err := url.Parse(cfg.HTTPProxy); err == nil && pu.Scheme != "" {
				hc.Transport = &http.Transport{Proxy: http.ProxyURL(pu)}
			}
		}
	}
	return &Provider{userAgent: cfg.UserAgent, client: hc, cookie: strings.TrimSpace(cfg.Cookie)}
}

func (p *Provider) Name() string { return "threads" }

func (p *Provider) Platform() downloader.Platform { return downloader.PlatformThreads }

func (p *Provider) Type() downloader.ProviderType { return downloader.ProviderNative }

func (p *Provider) MatchesURL(u string) bool {
	parsed, err := url.Parse(strings.TrimSpace(u))
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "threads.com" || host == "threads.net" || strings.HasSuffix(host, ".threads.com") || strings.HasSuffix(host, ".threads.net")
}

func (p *Provider) Resolve(ctx context.Context, req downloader.DownloadRequest) (*downloader.DownloadResult, error) {
	target := strings.TrimSpace(req.URL)
	target = strings.ReplaceAll(target, "://threads.net", "://www.threads.com")
	target = strings.ReplaceAll(target, "://www.threads.net", "://www.threads.com")

	if postRe.FindStringSubmatch(target) == nil && shareRe.MatchString(target) {
		if resolved := resolveShareURL(ctx, p.client, target, p.cookie); resolved != "" {
			target = resolved
		} else {
			return nil, downloader.ErrProviderUnavailable
		}
	}

	m := postRe.FindStringSubmatch(target)
	if m == nil {
		return nil, downloader.ErrInvalidURL
	}
	shortcode := m[1]

	page := loadPage(ctx, p.client, target, p.cookie)
	if page == "" {
		return nil, downloader.ErrProviderUnavailable
	}

	lsd := extractLsd(page)
	appID := extractAppId(page)
	blobs := extractJsonBlobs(page)
	posts := collectPosts(blobs)

	if len(posts) == 0 && lsd != "" && shortcode != "" {
		if postID := shortcodeToID(shortcode); postID != "" {
			posts = graphqlPost(ctx, p.client, lsd, appID, postID, target, p.cookie)
		}
	}

	var chosen *post
	for i := range posts {
		if strings.EqualFold(posts[i].code, shortcode) {
			chosen = &posts[i]
			break
		}
	}
	if chosen == nil {
		for i := range posts {
			if len(posts[i].media) > 0 {
				chosen = &posts[i]
				break
			}
		}
	}
	if chosen == nil || len(chosen.media) == 0 {
		return nil, downloader.ErrMediaNotFound
	}

	formats := make([]downloader.Format, 0, len(chosen.media))
	var thumb string
	for i, med := range chosen.media {
		switch med.kind {
		case "video":
			formats = append(formats, downloader.Format{Type: downloader.MediaVideo, URL: med.url, Quality: "video", Ext: "mp4"})
			if thumb == "" {
				thumb = med.thumb
			}
		default:
			formats = append(formats, downloader.Format{Type: downloader.MediaImage, URL: med.url, Quality: fmt.Sprintf("photo-%d", i+1), Ext: "jpg"})
			if thumb == "" {
				thumb = med.url
			}
		}
	}

	author := ""
	if chosen.username != "" {
		author = "@" + chosen.username
	} else if chosen.fullName != "" {
		author = chosen.fullName
	}

	res := &downloader.DownloadResult{
		Platform:  downloader.PlatformThreads,
		URL:       target,
		Title:     chosen.caption,
		Thumbnail: thumb,
		Formats:   formats,
		Metadata: map[string]string{
			"source":    "threads",
			"shortcode": shortcode,
			"author":    author,
		},
	}
	res.Type = sameType(formats)
	if res.Type == "" {
		for _, f := range formats {
			if f.Type == downloader.MediaVideo {
				res.Type = downloader.MediaVideo
				break
			}
		}
	}
	if res.Thumbnail == "" {
		for _, f := range formats {
			if f.Type == downloader.MediaImage {
				res.Thumbnail = f.URL
				break
			}
		}
	}
	return res, nil
}

func (p *Provider) allowedMediaHost(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, suffix := range mediaHostSuffixes {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

var mediaHostSuffixes = []string{
	"fbcdn.net",
	"cdninstagram.com",
	"instagram.com",
	"threads.com",
	"threads.net",
}

func (p *Provider) StreamMedia(ctx context.Context, mediaURL string) (*downloader.MediaStream, error) {
	if !p.allowedMediaHost(mediaURL) {
		return nil, downloader.ErrInvalidURL
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, downloader.ErrProviderUnavailable
	}
	req.Header.Set("user-agent", p.userAgent)
	req.Header.Set("accept", "*/*")
	req.Header.Set("referer", "https://www.threads.com/")
	req.Header.Set("origin", "https://www.threads.com")
	if p.cookie != "" {
		req.Header.Set("cookie", p.cookie)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, downloader.ErrProviderUnavailable
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		resp.Body.Close()
		return nil, downloader.ErrProviderInvalidResponse
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	return &downloader.MediaStream{
		Body:        resp.Body,
		ContentType: contentType,
		Length:      resp.ContentLength,
	}, nil
}

func loadPage(ctx context.Context, client *http.Client, target, cookie string) string {
	if cookie != "" {
		if body := fetchPage(ctx, client, target, defaultUA, cookie); body != "" {
			return body
		}
	}
	for _, ua := range []string{crawlerUA, defaultUA} {
		if body := fetchPage(ctx, client, target, ua, ""); body != "" {
			return body
		}
	}
	return ""
}

func fetchPage(ctx context.Context, client *http.Client, target, ua, cookie string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if ua == defaultUA {
		req.Header.Set("Sec-Fetch-Dest", "document")
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-Site", "none")
		req.Header.Set("Sec-Fetch-User", "?1")
		req.Header.Set("Upgrade-Insecure-Requests", "1")
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && strings.Contains(string(body), "text_post_app_info") {
		return string(body)
	}
	return ""
}

func resolveShareURL(ctx context.Context, client *http.Client, target, cookie string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", defaultUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Sec-Fetch-User", "?1")
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	resp.Body.Close()
	final := resp.Request.URL.String()
	if postRe.MatchString(final) {
		return final
	}
	return ""
}

func shortcodeToID(code string) string {
	n := new(big.Int)
	base := big.NewInt(64)
	for _, ch := range code {
		i := strings.IndexRune(alphabet, ch)
		if i < 0 {
			return ""
		}
		n.Mul(n, base)
		n.Add(n, big.NewInt(int64(i)))
	}
	return n.String()
}

func extractLsd(html string) string {
	pats := []*regexp.Regexp{
		regexp.MustCompile(`LSD",\[\],\{"token":"([^"]+)"`),
		regexp.MustCompile(`"lsd"\s*:\s*"([^"]+)"`),
		regexp.MustCompile(`name="lsd"\s+value="([^"]+)"`),
	}
	for _, p := range pats {
		if m := p.FindStringSubmatch(html); m != nil {
			return m[1]
		}
	}
	return ""
}

func extractAppId(html string) string {
	if m := regexp.MustCompile(`"X-IG-App-ID":"(\d+)"`).FindStringSubmatch(html); m != nil {
		return m[1]
	}
	return defaultAppID
}

func sliceBalancedObject(src string, from, maxLen int) string {
	var bestStart, bestEnd int = -1, -1
	searchFrom := from
	for searchFrom >= 0 && from-searchFrom <= maxLen {
		start := strings.LastIndex(src[:searchFrom+1], "{")
		if start < 0 {
			break
		}
		depth := 0
		inStr := false
		esc := false
		end := -1
		for i := start; i < len(src) && i-start <= maxLen; i++ {
			c := src[i]
			if inStr {
				if esc {
					esc = false
				} else if c == '\\' {
					esc = true
				} else if c == '"' {
					inStr = false
				}
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					end = i
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			return ""
		}
		if from >= start && from <= end {
			if bestStart < 0 || len(src[start:end+1]) > len(src[bestStart:bestEnd+1]) {
				bestStart, bestEnd = start, end
			}
			if depth == 0 {
				break
			}
		}
		searchFrom = start - 1
	}
	if bestStart < 0 {
		return ""
	}
	return src[bestStart : bestEnd+1]
}

func parseLooseJSON(s string) map[string]any {
	var out map[string]any
	if json.Unmarshal([]byte(s), &out) == nil {
		return out
	}
	s2 := strings.ReplaceAll(s, `\"`, `"`)
	s2 = strings.ReplaceAll(s2, `\\`, `\`)
	if json.Unmarshal([]byte(s2), &out) == nil {
		return out
	}
	return nil
}

func extractJsonBlobs(html string) []map[string]any {
	needles := []string{`"text_post_app_info"`, `"image_versions2"`, `"video_versions"`}
	var objects []map[string]any
	seen := map[string]bool{}
	for _, needle := range needles {
		from := 0
		hits := 0
		for hits < 80 {
			idx := strings.Index(html[from:], needle)
			if idx < 0 {
				break
			}
			idx += from
			from = idx + len(needle)
			hits++
			raw := sliceBalancedObject(html, idx, blobWindow)
			if raw == "" {
				continue
			}
			sig := fmt.Sprintf("%d:%s", len(raw), trunc(raw))
			if seen[sig] {
				continue
			}
			seen[sig] = true
			if obj := parseLooseJSON(raw); obj != nil {
				objects = append(objects, obj)
			}
		}
	}
	return objects
}

func trunc(s string) string {
	if len(s) <= 60 {
		return s
	}
	return s[20:60]
}

func pickBestURL(versions any) (string, int64, int64) {
	arr, ok := versions.([]any)
	if !ok || len(arr) == 0 {
		return "", 0, 0
	}
	type cand struct {
		url string
		w   int64
		h   int64
	}
	var scored []cand
	for _, v := range arr {
		mItem, ok := v.(map[string]any)
		if !ok {
			continue
		}
		u := firstString(mItem, "url", "uri", "src")
		if u == "" {
			continue
		}
		scored = append(scored, cand{u, numOf(mItem["width"], mItem["config_width"]), numOf(mItem["height"], mItem["config_height"])})
	}
	if len(scored) == 0 {
		return "", 0, 0
	}
	sort.Slice(scored, func(i, j int) bool { return scored[i].w*scored[i].h > scored[j].w*scored[j].h })
	return scored[0].url, scored[0].w, scored[0].h
}

func mediaFromNode(node map[string]any) []mediaItem {
	if node == nil {
		return nil
	}
	if cm, ok := node["carousel_media"].([]any); ok && len(cm) > 0 {
		var out []mediaItem
		for _, c := range cm {
			if mItem, ok := c.(map[string]any); ok {
				out = append(out, mediaFromItem(mItem)...)
			}
		}
		return out
	}
	if out := mediaFromItem(node); len(out) > 0 {
		return out
	}
	info, _ := node["text_post_app_info"].(map[string]any)
	if info != nil {
		if quoted, ok := info["quoted_attachment_post"].(map[string]any); ok {
			if out := mediaFromNode(quoted); len(out) > 0 {
				return out
			}
		}
		if share, ok := info["share_info"].(map[string]any); ok {
			if quoted, ok := share["quoted_attachment_post"].(map[string]any); ok {
				if out := mediaFromNode(quoted); len(out) > 0 {
					return out
				}
			}
		}
	}
	return nil
}

func mediaFromItem(mItem map[string]any) []mediaItem {
	var out []mediaItem
	if mItem == nil {
		return out
	}
	if vURL, _, _ := pickBestURL(mItem["video_versions"]); vURL != "" {
		thumb := ""
		if tURL, _, _ := imageURL(mItem); tURL != "" {
			thumb = tURL
		}
		return []mediaItem{{kind: "video", url: vURL, thumb: thumb}}
	}
	if iURL, _, _ := imageURL(mItem); iURL != "" {
		return []mediaItem{{kind: "photo", url: iURL}}
	}
	if nested, ok := mItem["media"].(map[string]any); ok {
		return mediaFromItem(nested)
	}
	return out
}

func imageURL(mItem map[string]any) (string, int64, int64) {
	if iv2, ok := mItem["image_versions2"].(map[string]any); ok {
		if cand, ok := iv2["candidates"].([]any); ok {
			if u, w, h := pickBestURL(cand); u != "" {
				return u, w, h
			}
		}
		if u, w, h := pickBestURL(iv2); u != "" {
			return u, w, h
		}
	}
	return pickBestURL(mItem["candidates"])
}

func collectPosts(roots []map[string]any) []post {
	var posts []post
	seen := map[string]bool{}
	for _, root := range roots {
		walk(root, func(node map[string]any) {
			if node == nil {
				return
			}
			_, hasInfo := node["text_post_app_info"]
			_, hasIV2 := node["image_versions2"]
			_, hasVV := node["video_versions"]
			_, hasUser := node["user"]
			_, hasPK := node["pk"]
			if !hasInfo && !((hasIV2 || hasVV) && (hasUser || hasPK)) {
				return
			}
			user, _ := node["user"].(map[string]any)
			if user == nil {
				user, _ = node["owner"].(map[string]any)
			}
			if user == nil {
				user = map[string]any{}
			}
			caption := captionOf(node)
			media := mediaFromNode(node)
			code := firstString(node, "code", "shortcode")
			key := code
			if key == "" {
				key = firstString(node, "pk")
			}
			if key == "" {
				key = mediaKey(media)
			}
			if seen[key] {
				if code != "" || len(media) > 0 {
					return
				}
				for i := range posts {
					if posts[i].code == "" && len(posts[i].media) == 0 && postKey(posts[i]) == key {
						posts[i] = post{
							code:     code,
							caption:  caption,
							username: firstString(user, "username"),
							fullName: firstString(user, "full_name"),
							media:    media,
						}
						break
					}
				}
				return
			}
			seen[key] = true
			posts = append(posts, post{
				code:     code,
				caption:  caption,
				username: firstString(user, "username"),
				fullName: firstString(user, "full_name"),
				media:    media,
			})
		})
	}
	return posts
}

func captionOf(node map[string]any) string {
	if c, ok := node["caption"].(map[string]any); ok {
		if s := firstString(c, "text"); s != "" {
			return s
		}
	}
	if s := firstString(node, "caption"); s != "" {
		return s
	}
	if info, ok := node["text_post_app_info"].(map[string]any); ok {
		if tf, ok := info["text_fragments"].(map[string]any); ok {
			if s := firstString(tf, "text"); s != "" {
				return s
			}
		}
	}
	return ""
}

func postKey(p post) string {
	if p.code != "" {
		return p.code
	}
	return mediaKey(p.media)
}

func mediaKey(media []mediaItem) string {
	parts := make([]string, len(media))
	for i, mItem := range media {
		parts[i] = mItem.url
	}
	return strings.Join(parts, "|")
}

func walk(v any, fn func(map[string]any)) {
	switch n := v.(type) {
	case map[string]any:
		fn(n)
		for _, child := range n {
			walk(child, fn)
		}
	case []any:
		for _, child := range n {
			walk(child, fn)
		}
	}
}

func graphqlPost(ctx context.Context, client *http.Client, lsd, appID, postID, referer, cookie string) []post {
	variables, _ := json.Marshal(map[string]string{"postID": postID})
	body := url.Values{}
	body.Set("lsd", lsd)
	body.Set("variables", string(variables))
	body.Set("doc_id", defaultDocPost)

	for _, endpoint := range strings.Split(graphqlHosts, "|") {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body.Encode()))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Ig-App-Id", appID)
		req.Header.Set("X-Fb-Lsd", lsd)
		req.Header.Set("X-Asbd-Id", defaultASBDID)
		req.Header.Set("X-Fb-Friendly-Name", "BarcelonaPostPageQuery")
		req.Header.Set("Origin", endpoint)
		req.Header.Set("Referer", referer)
		req.Header.Set("Accept", "*/*")
		req.Header.Set("User-Agent", defaultUA)
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}

		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			continue
		}
		text := string(raw)
		if text == "" || strings.HasPrefix(strings.TrimSpace(text), "<") {
			continue
		}
		var parsed map[string]any
		if json.Unmarshal(raw, &parsed) != nil {
			continue
		}
		return collectPosts([]map[string]any{parsed})
	}
	return nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, _ := m[k].(string); strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func numOf(vals ...any) int64 {
	for _, v := range vals {
		if v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			return int64(n)
		case float32:
			return int64(n)
		case int:
			return int64(n)
		case int64:
			return n
		case json.Number:
			i, _ := n.Int64()
			return i
		}
	}
	return 0
}

func sameType(formats []downloader.Format) downloader.MediaType {
	if len(formats) == 0 {
		return ""
	}
	t := formats[0].Type
	for _, f := range formats[1:] {
		if f.Type != t {
			return ""
		}
	}
	return t
}
