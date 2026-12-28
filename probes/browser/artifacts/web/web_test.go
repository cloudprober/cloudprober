// Copyright 2025 The Cloudprober Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package web

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudprober/cloudprober/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTmplData(t *testing.T) {
	// 2025-05-19T18:28:15-07:00 is the current time reference
	tsDirs := []DirEntry{
		{Path: "/tmp/2025-05-18/1234", ModTime: time.Date(2025, 5, 18, 10, 11, 12, 0, time.FixedZone("PDT", -7*3600)), Failed: false},
		{Path: "/tmp/2025-05-18/5678", ModTime: time.Date(2025, 5, 18, 11, 22, 33, 0, time.FixedZone("PDT", -7*3600)), Failed: true},
		{Path: "/tmp/2025-05-19/9999", ModTime: time.Date(2025, 5, 19, 9, 0, 0, 0, time.FixedZone("PDT", -7*3600)), Failed: false},
	}

	result := tmplData(tsDirs)
	assert.Equal(t, 2, len(result), "should group by date directories")

	// Find 2025-05-18 group
	var group18, group19 *tmplDateData
	for _, g := range result {
		if g.DateDir == "2025-05-18" {
			group18 = g
		} else if g.DateDir == "2025-05-19" {
			group19 = g
		}
	}
	if assert.NotNil(t, group18, "2025-05-18 group exists") {
		assert.Equal(t, 2, len(group18.TSDirs), "should have 2 entries for 2025-05-18")
		assert.Equal(t, "1234", group18.TSDirs[0].Timestamp)
		assert.Equal(t, "10:11:12 PDT", group18.TSDirs[0].TimeStr)
		assert.False(t, group18.TSDirs[0].Failed)
		assert.Equal(t, "5678", group18.TSDirs[1].Timestamp)
		assert.Equal(t, "11:22:33 PDT", group18.TSDirs[1].TimeStr)
		assert.True(t, group18.TSDirs[1].Failed)
	}
	if assert.NotNil(t, group19, "2025-05-19 group exists") {
		assert.Equal(t, 1, len(group19.TSDirs), "should have 1 entry for 2025-05-19")
		assert.Equal(t, "9999", group19.TSDirs[0].Timestamp)
		assert.Equal(t, "09:00:00 PDT", group19.TSDirs[0].TimeStr)
		assert.False(t, group19.TSDirs[0].Failed)
	}
}

func TestSubstitutionForTreePath(t *testing.T) {
	tests := []struct {
		name     string
		urlPath  string
		basePath string
		global   bool
		expFrom  string
		expTo    string
		expErr   bool
	}{
		{
			name:     "global valid path",
			urlPath:  "/artifacts/probe1/tree/test.txt",
			basePath: "/artifacts/",
			global:   true,
			expFrom:  "/artifacts/probe1/tree",
			expTo:    "/probe1",
			expErr:   false,
		},
		{
			name:     "probe valid path",
			urlPath:  "/artifacts/probe1/tree/test.txt",
			basePath: "/artifacts/probe1",
			global:   false,
			expFrom:  "/artifacts/probe1/tree",
			expTo:    "/",
			expErr:   false,
		},
		{
			name:     "global invalid path (missing tree)",
			urlPath:  "/artifacts/probe1/notree/test.txt",
			basePath: "/artifacts/",
			global:   true,
			expErr:   true,
		},
		{
			name:     "global invalid path (wrong place)",
			urlPath:  "/artifacts/tree/test.txt",
			basePath: "/artifacts/",
			global:   true,
			expErr:   true,
		},
		{
			name:     "probe invalid path (missing tree)",
			urlPath:  "/artifacts/notree/test.txt",
			basePath: "/artifacts/",
			global:   false,
			expErr:   true,
		},
		{
			name:     "probe invalid path (wrong place)",
			urlPath:  "/probe1/x/tree/test.txt",
			basePath: "/probe1",
			global:   false,
			expErr:   true,
		},
		{
			name:     "global invalid probe name (dot)",
			urlPath:  "/artifacts/./tree/test.txt",
			basePath: "/artifacts/",
			global:   true,
			expErr:   true,
		},
		{
			name:     "global invalid probe name (dotdot)",
			urlPath:  "/artifacts/../tree/test.txt",
			basePath: "/artifacts/",
			global:   true,
			expErr:   true,
		},
		{
			name:     "global invalid probe name (backslash)",
			urlPath:  `/artifacts/a\b/tree/test.txt`,
			basePath: "/artifacts/",
			global:   true,
			expErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, prefix, err := substitutionForTreePath(tt.urlPath, tt.basePath, tt.global)
			if tt.expErr {
				if err == nil {
					t.Errorf("expected error but got none")
				}
				return
			}
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if path != tt.expFrom {
				t.Errorf("expected path %q, got %q", tt.expFrom, path)
			}
			if prefix != tt.expTo {
				t.Errorf("expected prefix %q, got %q", tt.expTo, prefix)
			}
		})
	}
}

func verifyWebServerResponse(t *testing.T, mux *http.ServeMux, path string, expectedStatus int, expectedBody string) {
	req, err := http.NewRequest("GET", path, nil)
	assert.NoError(t, err)
	rr := httptest.NewRecorder()

	mux.ServeHTTP(rr, req)

	assert.Equal(t, expectedStatus, rr.Code)
	if expectedBody != "-" {
		assert.Equal(t, expectedBody, rr.Body.String(), "path: %s", path)
	}
}

func TestServeArtifacts(t *testing.T) {
	tmpDir := t.TempDir()
	assert.NoError(t, os.Mkdir(filepath.Join(tmpDir, "probe1"), 0755))
	assert.NoError(t, os.WriteFile(filepath.Join(tmpDir, "probe1", "test.txt"), []byte("test"), 0644))
	assert.NoError(t, os.Mkdir(filepath.Join(tmpDir, "probe2"), 0755))
	assert.NoError(t, os.WriteFile(filepath.Join(tmpDir, "probe2", "test.txt"), []byte("test"), 0644))

	oldSrvMux := state.DefaultHTTPServeMux()
	defer func() {
		state.SetDefaultHTTPServeMux(oldSrvMux)
	}()

	mux := http.NewServeMux()
	state.SetDefaultHTTPServeMux(mux)

	// Serve a simple status endpoint
	state.AddWebHandler("/status/{$}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("status"))
	})

	tests := []struct {
		name              string
		path              string
		globalPath        string
		root              string
		globalRoot        string
		url               []string
		expectedPattern   []string
		expectedBody      []string
		expectedArtifacts []string
		expectError       bool
	}{
		{
			name:        "empty path",
			path:        "",
			root:        tmpDir,
			expectError: true,
		},
		{
			name:        "existing path",
			path:        "/status/",
			root:        tmpDir,
			expectError: true,
		},
		{
			name:       "valid path and root",
			path:       "/artifacts/probe1",
			globalPath: "/artifacts",
			root:       filepath.Join(tmpDir, "probe1"),
			globalRoot: tmpDir,
			url: []string{
				"/artifacts/probe1/tree/test.txt",
				"/artifacts/probe1/",
				"/artifacts/probe2/tree/test.txt", // handled by global
				"/artifacts/probe2/",              // handled by global
				"/artifacts/",                     // global root
			},
			expectedPattern: []string{
				"/artifacts/probe1/tree/",
				"/artifacts/probe1/{$}",
				"/artifacts/{probeName}/tree/", // handled by global
				"/artifacts/{probeName}/{$}",   // handled by global
				"/artifacts/{$}",               // global root
			},
			expectedBody:      []string{"test", "-", "test", "-", "-"},
			expectedArtifacts: []string{"/artifacts/", "/artifacts/probe1/"},
			expectError:       false,
		},
		{
			name:        "same path, existing handler",
			path:        "/artifacts/probe1/",
			root:        tmpDir,
			expectError: true,
		},
		{
			name:              "path with trailing slash",
			path:              "/artifacts2/probe1/",
			root:              filepath.Join(tmpDir, "probe1"),
			url:               []string{"/artifacts2/probe1/tree/test.txt", "/artifacts2/probe1/"},
			expectedPattern:   []string{"/artifacts2/probe1/tree/", "/artifacts2/probe1/{$}"},
			expectedBody:      []string{"test", "-"},
			expectedArtifacts: []string{"/artifacts2/probe1/"},
			expectError:       false,
		},
		{
			name:       "valid path and root - deeper",
			path:       "/x/y/probe1",
			globalPath: "/z/a",
			root:       filepath.Join(tmpDir, "probe1"),
			globalRoot: tmpDir,
			url: []string{
				"/x/y/probe1/tree/test.txt",
				"/x/y/probe1/",
				"/z/a/probe2/tree/test.txt", // handled by global
				"/z/a/probe2/",              // handled by global
			},
			expectedPattern: []string{
				"/x/y/probe1/tree/",
				"/x/y/probe1/{$}",
				"/z/a/{probeName}/tree/", // handled by global
				"/z/a/{probeName}/{$}",   // handled by global
			},
			expectedBody:      []string{"test", "-", "test", "-", "-"},
			expectedArtifacts: []string{"/x/y/probe1/", "/z/a/"},

			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ServeArtifacts(tt.path, tt.root, false)
			if tt.expectError {
				assert.Error(t, err)
				t.Log(err)
				return
			}

			if tt.globalPath != "" {
				err = ServeArtifacts(tt.globalPath, tt.globalRoot, true)
			}
			if tt.expectError {
				assert.Error(t, err)
				t.Log(err)
				return
			}

			assert.NoError(t, err)

			// Check if the handler was added
			for i, u := range tt.url {
				handler, pattern := mux.Handler(&http.Request{URL: &url.URL{Path: u}})
				assert.NotNil(t, handler)
				assert.Equal(t, tt.expectedPattern[i], pattern)
			}

			// Check if the file is served correctly
			for i, u := range tt.url {
				verifyWebServerResponse(t, mux, u, http.StatusOK, tt.expectedBody[i])
			}

			// Artifacts links must serve their page directly: a redirect from
			// the mux is to an absolute path, which loses any prefix that a
			// reverse proxy serves cloudprober under.
			for _, link := range tt.expectedArtifacts {
				assert.Contains(t, state.ArtifactsURLs(), link)
				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, httptest.NewRequest("GET", link, nil))
				assert.Equal(t, http.StatusOK, rr.Code, "GET %s, Location: %q", link, rr.Header().Get("Location"))
			}

			// For global paths, verify the root handler returns styled probe list
			if tt.globalPath != "" {
				req, err := http.NewRequest("GET", tt.globalPath+"/", nil)
				assert.NoError(t, err)
				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, req)
				body := rr.Body.String()
				assert.Contains(t, body, "<h3>Probes:</h3>", "global root should have styled probe list")
				assert.Contains(t, body, "cloudprober.css", "global root should include cloudprober CSS")
				assert.Contains(t, body, `<a href="probe1/">probe1/</a>`, "global root should list probe1")
				assert.Contains(t, body, `<a href="probe2/">probe2/</a>`, "global root should list probe2")
			}
		})
	}
}

func TestTSDirTmplEscaping(t *testing.T) {
	sampleDirs := []DirEntry{
		{Path: "/tmp/2025-05-18/1234", ModTime: time.Date(2025, 5, 18, 10, 11, 12, 0, time.UTC), Failed: false},
		{Path: "/tmp/2025-05-18/5678", ModTime: time.Date(2025, 5, 18, 11, 22, 33, 0, time.UTC), Failed: true},
	}

	tests := []struct {
		name           string
		path           string
		tsDirs         []DirEntry
		wantContains   []string
		wantNotContain []string
	}{
		{
			name:   "normal path with dirs",
			path:   "/artifacts/probe1/",
			tsDirs: sampleDirs,
			wantContains: []string{
				"<title>/artifacts/probe1 - Cloudprober</title>",
				`href="../../static/cloudprober.css"`,
				`<a href="tree/2025-05-18">2025-05-18</a>`,
				`<a href="tree/2025-05-18/1234">1234 (10:11:12 UTC)</a>`,
				`<a href="tree/2025-05-18/5678">5678 (11:22:33 UTC)</a>`,
				`<span class="failed">failed</span>`,
				"<script>\n" + artifactsJS + "\n</script>",
			},
		},
		{
			name: "template injection payload",
			path: `/artifacts/{{printf "%c/title%c%cscript%calert(1)%c/script%c" 60 62 60 62 60 62}}/`,
			wantContains: []string{
				"<title>/artifacts/{{printf &#34;%c/title%c%cscript%calert(1)%c/script%c&#34; 60 62 60 62 60 62}} - Cloudprober</title>",
			},
			wantNotContain: []string{
				"<script>alert(1)</script>",
			},
		},
		{
			name: "malformed template syntax",
			path: "/artifacts/{{/",
			wantContains: []string{
				"<title>/artifacts/{{ - Cloudprober</title>",
			},
		},
		{
			name: "raw html xss payload",
			path: "/artifacts/</title><script>alert(1)</script>/",
			wantContains: []string{
				"<title>/artifacts/&lt;/title&gt;&lt;script&gt;alert(1)&lt;/script&gt; - Cloudprober</title>",
			},
			wantNotContain: []string{
				"</title><script>alert(1)</script>",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			err := tsDirTmpl.Execute(&buf, newTSDirTmplData(tt.path, tt.tsDirs))
			require.NoError(t, err)
			body := buf.String()
			for _, want := range tt.wantContains {
				assert.Contains(t, body, want)
			}
			for _, unwanted := range tt.wantNotContain {
				assert.NotContains(t, body, unwanted)
			}
		})
	}
}

func TestServeArtifactsProbeNameValidation(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(tmpDir, "probe1"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "probe1", "test.txt"), []byte("ok"), 0644))
	require.NoError(t, os.Mkdir(filepath.Join(tmpDir, "my-probe_1.0"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "my-probe_1.0", "test.txt"), []byte("ok"), 0644))

	oldSrvMux := state.DefaultHTTPServeMux()
	defer state.SetDefaultHTTPServeMux(oldSrvMux)

	mux := http.NewServeMux()
	state.SetDefaultHTTPServeMux(mux)

	require.NoError(t, ServeArtifacts("/artifacts", tmpDir, true))

	invalidPaths := []string{
		"/artifacts/foo%2f..%2fprobe1/",
		"/artifacts/%7b%7bprintf%7d%7d%2f..%2fprobe1/",
		"/artifacts/..%2fprobe1/",
		"/artifacts/foo%5cprobe1/",
		"/artifacts/probe1%00/",
		"/artifacts/%2e%2e/",
		"/artifacts/%2e/",
		"/artifacts/foo%2f..%2fprobe1/tree/test.txt",
		"/artifacts/%2e/tree/probe1/test.txt",
		"/artifacts/%2e%2e/tree/test.txt",
		"/artifacts/..%5cprobe1/tree/test.txt",
	}
	for _, p := range invalidPaths {
		t.Run("invalid_"+p, func(t *testing.T) {
			req := httptest.NewRequest("GET", p, nil)
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			assert.Equal(t, http.StatusNotFound, rr.Code, "path: %s", p)
		})
	}

	validPaths := []struct {
		path        string
		contentType string
	}{
		{"/artifacts/my-probe_1.0/", "text/html; charset=utf-8"},
		{"/artifacts/my-probe_1.0/tree/test.txt", ""},
	}
	for _, tc := range validPaths {
		t.Run("valid_"+tc.path, func(t *testing.T) {
			req := httptest.NewRequest("GET", tc.path, nil)
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			assert.Equal(t, http.StatusOK, rr.Code, "path: %s", tc.path)
			if tc.contentType != "" {
				assert.Equal(t, tc.contentType, rr.Header().Get("Content-Type"))
			}
		})
	}

	t.Run("invalid query params do not reflect input", func(t *testing.T) {
		for _, q := range []string{"startTime=%3cscript%3ealert(1)%3c/script%3e", "endTime=%3cscript%3ealert(1)%3c/script%3e"} {
			req := httptest.NewRequest("GET", "/artifacts/probe1/?"+q, nil)
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Equal(t, "text/plain; charset=utf-8", rr.Header().Get("Content-Type"))
			assert.Equal(t, "nosniff", rr.Header().Get("X-Content-Type-Options"))
			assert.NotContains(t, rr.Body.String(), "<script>")
		}
	})

	t.Run("nonexistent probe returns 404 without leaking path", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/artifacts/nonexistent-probe/", nil)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusNotFound, rr.Code)
		assert.Equal(t, "text/plain; charset=utf-8", rr.Header().Get("Content-Type"))
		assert.Equal(t, "nosniff", rr.Header().Get("X-Content-Type-Options"))
		assert.NotContains(t, rr.Body.String(), tmpDir)
	})

	t.Run("xss probe name does not reflect payload or leak path", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/artifacts/%3cimg%20src=x%20onerror=alert(1)%3e/", nil)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		assert.Contains(t, []int{http.StatusNotFound, http.StatusInternalServerError}, rr.Code)
		assert.Equal(t, "text/plain; charset=utf-8", rr.Header().Get("Content-Type"))
		assert.Equal(t, "nosniff", rr.Header().Get("X-Content-Type-Options"))
		assert.NotContains(t, rr.Body.String(), tmpDir)
		assert.NotContains(t, rr.Body.String(), "<img")
	})
}
