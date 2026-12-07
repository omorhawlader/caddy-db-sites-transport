package dbsites

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

const testRulesTag = `<script type="application/json" id="ab-share-previews">[{"path":"/card/:slug","collection":"cards","match":"slug","title":"name","description":"tagline","image":"photo"}]</script>`

func TestParseShareRules(t *testing.T) {
	rules := parseShareRules("<head>" + testRulesTag + "</head>")
	if len(rules) != 1 || rules[0].Path != "/card/:slug" || rules[0].Image != "photo" {
		t.Fatalf("got %+v", rules)
	}
	bad := []string{
		``, `<script type="application/json" id="ab-share-previews">not json</script>`,
		`<script type="application/json" id="ab-share-previews">[{"path":"/card","collection":"cards","match":"slug","title":"name"}]</script>`,
		`<script type="application/json" id="ab-share-previews">[{"path":"/card/:id","collection":"Cards;drop","match":"slug","title":"name"}]</script>`,
		`<script type="application/json" id="ab-share-previews">[{"path":"/card/:id","collection":"cards","match":"slug","title":"a b"}]</script>`,
	}
	for _, b := range bad {
		if got := parseShareRules(b); len(got) != 0 {
			t.Errorf("%q: want no rules, got %+v", b, got)
		}
	}
}

func TestMatchShareRule(t *testing.T) {
	rules := parseShareRules(testRulesTag)
	cases := []struct {
		path, value string
		ok          bool
	}{
		{"/card/rahul", "rahul", true},
		{"/card/rahul/", "rahul", true},
		{"/card/rahul%20k", "rahul k", true},
		{"/card", "", false},
		{"/card/a/b", "", false},
		{"/Card/rahul", "", false},
		{"/", "", false},
		{"/card/" + strings.Repeat("x", 201), "", false},
		{"/card/%zz", "", false},
	}
	for _, c := range cases {
		_, v, ok := matchShareRule(rules, c.path)
		if ok != c.ok || v != c.value {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.path, v, ok, c.value, c.ok)
		}
	}
}

func TestApplyShareMeta(t *testing.T) {
	doc := "<html><head><title>MahaCard</title>\n" +
		`<meta name="description" content="App" />` + "\n" +
		`<meta property="og:title" content="MahaCard" />` + "\n" +
		`<meta property="og:type" content="website" />` + "\n" +
		`<meta property="og:description" content="App" />` + "\n" +
		`<meta name="twitter:card" content="summary" />` + "\n" +
		"</head><body></body></html>"
	out := applyShareMeta(doc, shareMeta{Title: `Rahul "R" <b>`, Description: "CEO & founder", Image: "https://cdn.example.com/r.jpg", Found: true})
	for _, want := range []string{
		"<title>Rahul &#34;R&#34; &lt;b&gt;</title>",
		`<meta property="og:title" content="Rahul &#34;R&#34; &lt;b&gt;" />`,
		`<meta property="og:description" content="CEO &amp; founder" />`,
		`<meta name="description" content="CEO &amp; founder" />`,
		`<meta property="og:image" content="https://cdn.example.com/r.jpg" />`,
		`<meta name="twitter:card" content="summary_large_image" />`,
		`<meta property="og:type" content="website" />`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in\n%s", want, out)
		}
	}
	if strings.Contains(out, `content="MahaCard"`) || strings.Contains(out, `content="App"`) || strings.Contains(out, `"summary"`) {
		t.Errorf("old tags left in\n%s", out)
	}
	// Title only: the app's own description stays.
	out = applyShareMeta(doc, shareMeta{Title: "Rahul", Found: true})
	if !strings.Contains(out, `<meta property="og:description" content="App" />`) || !strings.Contains(out, "<title>Rahul</title>") {
		t.Errorf("title-only result wrong\n%s", out)
	}
}

// End to end against a real database (local Supabase): a published app with rules, served through ServeHTTP.
// Run with DB_SITES_TEST_DATABASE_URL=postgres://… DB_SITES_TEST_APP_ID=<published app id with a public collection>
// DB_SITES_TEST_COLLECTION=<that public collection> DB_SITES_TEST_HOST=<the app's host>.
func TestSharePreviewEndToEnd(t *testing.T) {
	dsn, appID, coll, host := os.Getenv("DB_SITES_TEST_DATABASE_URL"), os.Getenv("DB_SITES_TEST_APP_ID"),
		os.Getenv("DB_SITES_TEST_COLLECTION"), os.Getenv("DB_SITES_TEST_HOST")
	if dsn == "" || appID == "" || coll == "" || host == "" {
		t.Skip("set DB_SITES_TEST_DATABASE_URL, DB_SITES_TEST_APP_ID, DB_SITES_TEST_COLLECTION, DB_SITES_TEST_HOST")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var publishID, oldHTML, subAccount string
	if err := pool.QueryRow(ctx, `SELECT p.id::text, p.html, a.sub_account_id::text FROM app_builder_apps a
		JOIN app_builder_publishes p ON p.id = a.published_publish_id WHERE a.id = $1::uuid`, appID).Scan(&publishID, &oldHTML, &subAccount); err != nil {
		t.Fatal(err)
	}
	rules := `<script type="application/json" id="ab-share-previews">[` +
		`{"path":"/card/:slug","collection":"` + coll + `","match":"slug","title":"name","description":"tagline","image":"photo"},` +
		`{"path":"/secret/:slug","collection":"zz_share_secret","match":"slug","title":"name"}]</script>`
	newHTML := strings.Replace(oldHTML, "</head>", rules+"\n</head>", 1)
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`UPDATE app_builder_publishes SET html = $2 WHERE id = $1::uuid`, publishID, newHTML)
	mustExec(`INSERT INTO app_builder_collections (app_id, sub_account_id, name, access) VALUES ($1::uuid, $2::uuid, 'zz_share_secret', 'owner') ON CONFLICT DO NOTHING`, appID, subAccount)
	mustExec(`INSERT INTO app_builder_records (sub_account_id, app_id, collection, data) VALUES
		($2::uuid, $1::uuid, $3, '{"slug":"zz-rahul","name":"Rahul <b>Sharma</b>","tagline":"Builds things","photo":"https://cdn.example.com/r.jpg"}'),
		($2::uuid, $1::uuid, 'zz_share_secret', '{"slug":"zz-rahul","name":"SECRET NAME"}')`, appID, subAccount, coll)
	defer func() {
		_, _ = pool.Exec(ctx, `UPDATE app_builder_publishes SET html = $2 WHERE id = $1::uuid`, publishID, oldHTML)
		_, _ = pool.Exec(ctx, `DELETE FROM app_builder_records WHERE app_id = $1::uuid AND data->>'slug' = 'zz-rahul'`, appID)
		_, _ = pool.Exec(ctx, `DELETE FROM app_builder_collections WHERE app_id = $1::uuid AND name = 'zz_share_secret'`, appID)
	}()

	h := &Handler{CacheClearPath: "/__db_sites_cache_clear", pool: pool, cache: newResponseCache(), shares: &shareCache{}, logger: zap.NewNop()}
	get := func(path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
		rec := httptest.NewRecorder()
		if err := h.ServeHTTP(rec, req, nil); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	card := get("/card/zz-rahul")
	for _, want := range []string{
		`<meta property="og:title" content="Rahul &lt;b&gt;Sharma&lt;/b&gt;" />`,
		`<meta property="og:description" content="Builds things" />`,
		`<meta property="og:image" content="https://cdn.example.com/r.jpg" />`,
		"<title>Rahul &lt;b&gt;Sharma&lt;/b&gt;</title>",
	} {
		if !strings.Contains(card, want) {
			t.Errorf("/card/zz-rahul missing %s", want)
		}
	}
	if strings.Contains(card, "<b>Sharma") {
		t.Error("unescaped value in the page")
	}
	for _, p := range []string{"/", "/card/nobody", "/secret/zz-rahul", "/other/zz-rahul"} {
		body := get(p)
		if body != newHTML {
			t.Errorf("%s: want the normal page unchanged (got %d bytes, want %d): %.300s", p, len(body), len(newHTML), body)
		}
		if strings.Contains(body, "SECRET NAME") {
			t.Errorf("%s: a non-public record leaked", p)
		}
	}
}
