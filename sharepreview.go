package dbsites

// Link previews per page for App Builder apps.
//
// WhatsApp, Facebook, Slack … build a link preview from the HTML this server sends; they never run the app's
// JavaScript. An app is one document for every path, so every link of an app showed the same app name. A published
// app may now carry preview rules in its head (written by the App Builder publish step):
//
//	<script type="application/json" id="ab-share-previews">[{"path":"/card/:slug","collection":"cards",
//	  "match":"slug","title":"name","description":"tagline","image":"photo"}]</script>
//
// When the request path matches a rule, app_builder_share_preview(...) returns that ONE record's title /
// description / picture (the database only answers for a published app and a PUBLIC collection, text cut short,
// https pictures only). The values are HTML-escaped here and written into the page's title and preview tags.
// Anything wrong (no rule, no record, a DB error, a slow DB) = the normal page, exactly as before.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"html"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

const sharePreviewRPC = `SELECT title, description, image FROM app_builder_share_preview($1, $2, $3, $4, $5, $6, $7)`

const (
	maxShareRules      = 10
	maxShareValueLen   = 200
	sharePreviewTTL    = 5 * time.Minute
	sharePreviewMax    = 10000
	sharePreviewDBWait = 2 * time.Second
)

type shareRule struct {
	Path        string `json:"path"`
	Collection  string `json:"collection"`
	Match       string `json:"match"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Image       string `json:"image"`
}

var (
	shareRulesTag   = regexp.MustCompile(`(?s)<script type="application/json" id="ab-share-previews">(.*?)</script>`)
	shareName       = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	shareField      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
	shareFixed      = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,60}$`)
	shareParam      = regexp.MustCompile(`^:[A-Za-z_][A-Za-z0-9_]{0,30}$`)
	pageTitleTag    = regexp.MustCompile(`(?is)<title>.*?</title>`)
	previewMetaTags = regexp.MustCompile(`(?i)<meta\s+(?:name|property)="(description|og:title|og:description|og:image|twitter:card|twitter:title|twitter:description|twitter:image)"[^>]*>\n?`)
)

// parseShareRules reads the rules from a published app's HTML. Rules that are not exactly right are dropped.
func parseShareRules(doc string) []shareRule {
	m := shareRulesTag.FindStringSubmatch(doc)
	if m == nil {
		return nil
	}
	var raw []shareRule
	if err := json.Unmarshal([]byte(m[1]), &raw); err != nil {
		return nil
	}
	rules := make([]shareRule, 0, len(raw))
	for _, r := range raw {
		if len(rules) == maxShareRules {
			break
		}
		if !validSharePath(r.Path) || !shareName.MatchString(r.Collection) || !shareField.MatchString(r.Match) ||
			!shareField.MatchString(r.Title) ||
			(r.Description != "" && !shareField.MatchString(r.Description)) ||
			(r.Image != "" && !shareField.MatchString(r.Image)) {
			continue
		}
		rules = append(rules, r)
	}
	return rules
}

func validSharePath(p string) bool {
	if !strings.HasPrefix(p, "/") {
		return false
	}
	parts := strings.Split(p[1:], "/")
	if len(parts) < 1 || len(parts) > 6 {
		return false
	}
	params := 0
	for _, part := range parts {
		switch {
		case shareParam.MatchString(part):
			params++
		case !shareFixed.MatchString(part):
			return false
		}
	}
	return params == 1
}

// matchShareRule finds the rule for an escaped request path and the link's value (unescaped).
func matchShareRule(rules []shareRule, escapedPath string) (shareRule, string, bool) {
	trimmed := strings.Trim(escapedPath, "/")
	if trimmed == "" {
		return shareRule{}, "", false
	}
	got := strings.Split(trimmed, "/")
	for _, r := range rules {
		want := strings.Split(r.Path[1:], "/")
		if len(want) != len(got) {
			continue
		}
		value, ok := "", true
		for i, w := range want {
			if strings.HasPrefix(w, ":") {
				v, err := url.PathUnescape(got[i])
				if err != nil || v == "" || len(v) > maxShareValueLen {
					ok = false
					break
				}
				value = v
			} else if w != got[i] {
				ok = false
				break
			}
		}
		if ok {
			return r, value, true
		}
	}
	return shareRule{}, "", false
}

type shareMeta struct {
	Title       string
	Description string
	Image       string
	Found       bool
}

type shareCache struct {
	mu      sync.Mutex
	entries map[string]shareCacheEntry
}

type shareCacheEntry struct {
	meta    shareMeta
	expires time.Time
}

func (c *shareCache) get(key string) (shareMeta, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || time.Now().After(e.expires) {
		return shareMeta{}, false
	}
	return e.meta, true
}

func (c *shareCache) set(key string, meta shareMeta) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || len(c.entries) >= sharePreviewMax {
		c.entries = make(map[string]shareCacheEntry)
	}
	c.entries[key] = shareCacheEntry{meta: meta, expires: time.Now().Add(sharePreviewTTL)}
}

func (c *shareCache) clear() {
	c.mu.Lock()
	c.entries = nil
	c.mu.Unlock()
}

// withSharePreview answers the page to send for this path: the site itself, or a copy with that record's preview.
func (h *Handler) withSharePreview(ctx context.Context, site *publishedSite, escapedPath string) *publishedSite {
	if site.ResolvedVia != routeMicroApp || len(site.ShareRules) == 0 || h.pool == nil || h.shares == nil {
		return site
	}
	rule, value, ok := matchShareRule(site.ShareRules, escapedPath)
	if !ok {
		return site
	}
	appID := strings.TrimPrefix(site.Slug, "app--")
	key := site.CacheETag + "|" + appID + "|" + rule.Path + "|" + value
	meta, hit := h.shares.get(key)
	if !hit {
		var err error
		meta, err = h.querySharePreview(ctx, appID, rule, value)
		if err != nil {
			h.logger.Warn("db_sites share preview lookup failed; serving the normal page",
				zap.String("app_id", appID), zap.String("rule", rule.Path), zap.Error(err))
			return site
		}
		h.shares.set(key, meta)
	}
	if !meta.Found {
		return site
	}
	doc := applyShareMeta(site.HTML, meta)
	cp := *site
	cp.HTML = doc
	cp.CacheETag = weakETag(doc)
	return &cp
}

func (h *Handler) querySharePreview(ctx context.Context, appID string, rule shareRule, value string) (shareMeta, error) {
	ctx, cancel := context.WithTimeout(ctx, sharePreviewDBWait)
	defer cancel()
	var title, description, image sql.NullString
	err := h.pool.QueryRow(ctx, sharePreviewRPC, appID, rule.Collection, rule.Match, value, rule.Title,
		nullIfEmpty(rule.Description), nullIfEmpty(rule.Image)).Scan(&title, &description, &image)
	if err != nil {
		if isNoRows(err) {
			return shareMeta{}, nil
		}
		return shareMeta{}, err
	}
	if !title.Valid || title.String == "" {
		return shareMeta{}, nil
	}
	return shareMeta{Title: title.String, Description: description.String, Image: image.String, Found: true}, nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// applyShareMeta writes the record's title / description / picture into the page head (all values escaped).
// The app's own description and picture stay when the record has none.
func applyShareMeta(doc string, m shareMeta) string {
	t := html.EscapeString(m.Title)
	drop := map[string]bool{"og:title": true, "twitter:title": true}
	tags := `<meta property="og:title" content="` + t + `" />` + "\n"
	if m.Description != "" {
		d := html.EscapeString(m.Description)
		drop["description"], drop["og:description"], drop["twitter:description"] = true, true, true
		tags += `<meta name="description" content="` + d + `" />` + "\n" +
			`<meta property="og:description" content="` + d + `" />` + "\n"
	}
	if m.Image != "" {
		drop["og:image"], drop["twitter:image"], drop["twitter:card"] = true, true, true
		tags += `<meta property="og:image" content="` + html.EscapeString(m.Image) + `" />` + "\n" +
			`<meta name="twitter:card" content="summary_large_image" />` + "\n"
	}
	doc = previewMetaTags.ReplaceAllStringFunc(doc, func(tag string) string {
		name := strings.ToLower(previewMetaTags.FindStringSubmatch(tag)[1])
		if drop[name] {
			return ""
		}
		return tag
	})
	if loc := pageTitleTag.FindStringIndex(doc); loc != nil {
		doc = doc[:loc[0]] + "<title>" + t + "</title>" + doc[loc[1]:]
	}
	if i := strings.Index(strings.ToLower(doc), "</head>"); i >= 0 {
		return doc[:i] + tags + doc[i:]
	}
	return doc
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }
