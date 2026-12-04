package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/urfave/cli"
)

func TestProbeCommand(t *testing.T) {
	ih1, ih2 := strings.Repeat("ab", 20), strings.Repeat("cd", 20)
	var mu sync.Mutex
	var uas, ranges []string
	var rangeMode bool
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uas, ranges = append(uas, r.UserAgent()), append(ranges, r.Header.Get("Range"))
		rm := rangeMode
		mu.Unlock()
		if rm {
			w.Header().Set("Content-Range", "bytes 0-0/734003200")
			w.Header().Set("ETag", `"5f3a"`)
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("x"))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="magnet:?xt=urn:btih:` + ih1 + `">a</a><a href="magnet:?xt=urn:btih:` + ih2 + `">b</a><a href="/f.torrent">t</a>`))
	}))
	defer a.Close()

	run := func(in string, args ...string) (lines []map[string]any, raw string, err error) {
		var out bytes.Buffer
		app := cli.NewApp()
		app.Commands = []cli.Command{probeCommand(strings.NewReader(in), &out, allowPorts(a))}
		err = app.Run(append([]string{"server", "probe"}, args...))
		raw = out.String()
		for _, l := range strings.Split(strings.TrimSpace(raw), "\n") {
			if l == "" {
				continue
			}
			m := map[string]any{}
			if e := json.Unmarshal([]byte(l), &m); e != nil {
				t.Fatalf("bad line %q: %v", l, e)
			}
			lines = append(lines, m)
		}
		return
	}
	last := func(s []string) string { mu.Lock(); defer mu.Unlock(); return s[len(s)-1] }

	ls, raw, err := run("", a.URL+"/secret-path")
	if err != nil || len(ls) != 1 {
		t.Fatal(err, raw)
	}
	l := ls[0]
	if l["n"] != 1.0 || l["host"] != "127.0.0.1" || l["ua"] != "honest" || l["status"] != 200.0 || l["kind"] != "page" ||
		l["magnets"] != 2.0 || l["hashes"] != 2.0 || l["torrent_links"] != 1.0 {
		t.Fatalf("got %v", l)
	}
	if strings.Contains(raw, "secret-path") {
		t.Fatal("address in the output")
	}
	if last(uas) != probeUA {
		t.Fatalf("ua %q", last(uas))
	}

	ls, _, err = run("", "--ua", "browser", a.URL+"/x")
	if err != nil || ls[0]["ua"] != "browser" || last(uas) != probeBrowserUA {
		t.Fatal(err, ls, last(uas))
	}

	mu.Lock()
	rangeMode = true
	mu.Unlock()
	ls, _, err = run("", "--range", a.URL+"/x")
	if err != nil || last(ranges) != "bytes=0-0" || ls[0]["content_range"] != "bytes 0-0/734003200" || ls[0]["etag"] != `"5f3a"` || ls[0]["kind"] != nil {
		t.Fatal(err, ls, last(ranges))
	}
	mu.Lock()
	rangeMode = false
	mu.Unlock()

	ls, _, err = run("# hosts\n\n" + a.URL + "/a\n" + a.URL + "/b\n")
	if err != nil || len(ls) != 2 || ls[0]["n"] != 1.0 || ls[1]["n"] != 2.0 {
		t.Fatal(err, ls)
	}

	if _, _, err = run("", "--ua", "other", a.URL); err == nil {
		t.Fatal("--ua other accepted")
	}
}
