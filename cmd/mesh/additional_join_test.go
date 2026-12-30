package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
)

func TestJoinClusterOpensSeparateEnrollment(t *testing.T) {
	const seed = "/ip4/127.0.0.1/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"
	makeInvite := func(dir, name string) (string, []byte) {
		desc, err := cluster.Create(dir, name, []string{seed})
		if err != nil {
			t.Fatal(err)
		}
		ca, _, err := enrollment.CreateAuthority("test")
		if err != nil {
			t.Fatal(err)
		}
		inv, err := cluster.NewInvite(dir, "https://127.0.0.1:1", "private", ca, nil, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(inv)
		if err != nil {
			t.Fatal(err)
		}
		return desc.Body.ID, raw
	}
	for _, role := range []string{"owner", "connected", "pending"} {
		t.Run(role, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			d := &devicePortal{ctx: ctx, dir: t.TempDir(), admin: localAdmin{disabled: true}, runtimeOptions: catalogui.RuntimeOptions{{Label: "Automatic"}}}
			defer func() { stop(); d.additional.wait() }()
			first := d.author()
			if role != "owner" {
				first = filepath.Join(t.TempDir(), "first")
			}
			id1, raw1 := makeInvite(first, "First")
			var key []byte
			if role == "owner" {
				d.owner = &ownerSettings{Name: "First"}
			} else {
				_, err := enrollment.NewJob(d.joinState(), raw1, id1, enrollment.Request{Name: "Existing", WeightsMiB: 256, DiskMiB: 512, CPUThreads: 1})
				if err != nil {
					t.Fatal(err)
				}
				key, err = os.ReadFile(filepath.Join(d.joinState(), enrollment.PeerKey))
				if err != nil {
					t.Fatal(err)
				}
				if role == "connected" {
					d.pages.cluster = "First"
					d.pages.handler = http.NotFoundHandler()
				}
			}
			h := d.routes(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "Existing enrollment") }), nil)
			get := func(path string) string {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1"+path, nil))
				if w.Code != 200 {
					t.Fatalf("%s: %d %s", path, w.Code, w.Header().Get("Location"))
				}
				return w.Body.String()
			}
			if !strings.Contains(get("/"), `href="/join-worker">Join cluster`) {
				t.Fatal("wrong join destination")
			}
			body := get("/join-worker")
			if !strings.Contains(body, `name="invite"`) || !strings.Contains(body, `action="/join-worker"`) || strings.Contains(body, "Existing enrollment") {
				t.Fatal("missing fresh form")
			}
			if role != "owner" && get("/enroll") != "Existing enrollment" {
				t.Fatal("lost primary enrollment")
			}
			id2, raw2 := makeInvite(filepath.Join(t.TempDir(), "second"), "Second")
			if !strings.Contains(get("/enroll?cluster_id="+id2), `name="cluster_id" value="`+id2+`"`) {
				t.Fatal("wrong trusted ID")
			}
			token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(body)[1]
			post := func(tok, id string, invite []byte, want int) {
				var b bytes.Buffer
				m := multipart.NewWriter(&b)
				for k, v := range map[string]string{"token": tok, "cluster_id": id, "name": "New", "disk": "512", "weights": "256", "memory_preset": "custom"} {
					if err := m.WriteField(k, v); err != nil {
						t.Fatal(err)
					}
				}
				f, err := m.CreateFormFile("invite", "test.mesh-invite")
				if err != nil {
					t.Fatal(err)
				}
				f.Write(invite)
				m.Close()
				r := httptest.NewRequest("POST", "http://127.0.0.1/join-worker", &b)
				r.Header.Set("Content-Type", m.FormDataContentType())
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != want {
					t.Fatalf("got %d, want %d: %s", w.Code, want, regexp.MustCompile(`role="alert">[^<]*`).FindString(w.Body.String()))
				}
			}
			post("wrong", id2, raw2, 403)
			post(token, id1, raw2, 422)
			post(token, id1, raw1, 422)
			post(token, id2, raw2, 303)
			post(token, id2, raw2, 422)
			if d.primaryID() != id1 || !strings.Contains(get("/"), ">Second</a>") {
				t.Fatal("lost membership")
			}
			if role != "owner" {
				after, err := os.ReadFile(filepath.Join(d.joinState(), enrollment.PeerKey))
				if err != nil || !bytes.Equal(key, after) {
					t.Fatal("primary key changed")
				}
			}
			stop()
			d.additional.wait()
			restored := &devicePortal{ctx: t.Context(), dir: d.dir, admin: d.admin, runtimeOptions: d.runtimeOptions}
			restored.ctx, stop = context.WithCancel(t.Context())
			defer func() { stop(); restored.additional.wait() }()
			if err := restored.restoreMemberships(); err != nil {
				t.Fatal(err)
			}
			rows := restored.additional.rows()
			if len(rows) != 1 || rows[0].Name != "Second" {
				t.Fatalf("restore: %+v", rows)
			}
			res, err := http.Get(rows[0].Enrollment)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			page, _ := io.ReadAll(res.Body)
			if res.StatusCode != 200 || !bytes.Contains(page, []byte("Second")) {
				t.Fatal("secondary enrollment not reachable")
			}
		})
	}
}
