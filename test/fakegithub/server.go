// Package fakegithub is an in-memory fake of the GitHub Actions runner scale
// set service, speaking the same HTTP protocol the official
// github.com/actions/scaleset SDK uses. Tests point the real SDK (through the
// internal/github adapter) at it, so the controller, scheduler and agent are
// exercised end to end without any network access or credentials.
//
// It is a test aid, not an implementation of GitHub: it models only what
// Baremetal relies on (scale sets, message sessions with ack/redelivery,
// statistics, job acquisition, JIT config generation, runner removal) plus
// fault injection for token expiry and temporary failures.
package fakegithub

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// Server is a running fake.
type Server struct {
	*httptest.Server
	Owner, Repo string

	mu         sync.Mutex
	nextID     int
	sets       map[int]*scaleSet
	byName     map[string]int
	runners    map[int]*runner
	byRunner   map[string]int
	jitCalls   int
	removed    []int
	fault      map[string]int // path substring → remaining injected 503s
	expireNext int            // number of upcoming message polls answered with 401 (expired token)
	pollWait   time.Duration
}

type scaleSet struct {
	ID       int
	Name     string
	Labels   []label
	Group    int
	queue    []*queued
	nextMsg  int
	sessions map[string]bool
	jobs     map[int64]*job
	cond     *sync.Cond
	acked    []int
}

type label struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type queued struct {
	id    int
	items []map[string]any
}

type job struct {
	reqID    int64
	state    string // available, acquired, running, done
	runner   string
	runnerID int
}

type runner struct {
	ID    int
	Name  string
	SetID int
}

// New starts a fake for https://<host>/owner/repo style URLs.
func New(owner, repo string) *Server {
	s := &Server{Owner: owner, Repo: repo, nextID: 100, sets: map[int]*scaleSet{}, byName: map[string]int{},
		runners: map[int]*runner{}, byRunner: map[string]int{}, fault: map[string]int{}, pollWait: 150 * time.Millisecond}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))

	return s
}

// ConfigURL is the registration URL to give the SDK.
func (s *Server) ConfigURL() string {
	if s.Repo == "" {
		return s.URL + "/" + s.Owner
	}

	return s.URL + "/" + s.Owner + "/" + s.Repo
}

func (s *Server) id() int { s.nextID++; return s.nextID }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	for sub, n := range s.fault {
		if n > 0 && strings.Contains(r.URL.Path, sub) {
			s.fault[sub]--
			s.mu.Unlock()
			http.Error(w, "injected failure", http.StatusServiceUnavailable)

			return
		}
	}
	s.mu.Unlock()

	p := r.URL.Path

	switch {
	case strings.HasSuffix(p, "/actions/runners/registration-token"):
		writeJSON(w, http.StatusCreated, map[string]any{"token": "registration-token", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	case strings.HasSuffix(p, "/actions/runner-registration"):
		s.registration(w)
	case strings.HasPrefix(p, "/queue/"):
		s.queueAPI(w, r)
	case strings.Contains(p, "/_apis/runtime/runnerscalesets"):
		s.scaleSetAPI(w, r)
	case strings.Contains(p, "/_apis/distributedtask/pools/0/agents"):
		s.agentAPI(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) registration(w http.ResponseWriter) {
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)), IssuedAt: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
	})
	signed, _ := tok.SignedString([]byte("fake"))

	writeJSON(w, http.StatusCreated, map[string]any{"url": s.URL + "/tenant/123/", "token": signed})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)

	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) setJSON(ss *scaleSet) map[string]any {
	return map[string]any{
		"id": ss.ID, "name": ss.Name, "runnerGroupId": ss.Group, "labels": ss.Labels,
		"RunnerSetting": map[string]any{"disableUpdate": true}, "createdOn": time.Now().UTC().Format(time.RFC3339),
		"statistics": s.stats(ss),
	}
}

func (s *Server) stats(ss *scaleSet) map[string]int {
	st := map[string]int{}

	for _, j := range ss.jobs {
		switch j.state {
		case "available":
			// Jobs routed to the scale set count as assigned demand even before
			// they are acquired: the message that announces a job already carries
			// statistics that include it (this is what lets scaling react at once).
			// Unverified against the real service: see docs/testing.md.
			st["totalAvailableJobs"]++
			st["totalAssignedJobs"]++
		case "acquired":
			st["totalAcquiredJobs"]++
			st["totalAssignedJobs"]++
		case "running":
			st["totalRunningJobs"]++
			st["totalAssignedJobs"]++
		}
	}

	for _, n := range []string{"totalAvailableJobs", "totalAcquiredJobs", "totalAssignedJobs", "totalRunningJobs", "totalRegisteredRunners", "totalBusyRunners", "totalIdleRunners"} {
		if _, ok := st[n]; !ok {
			st[n] = 0
		}
	}

	return st
}

func (s *Server) scaleSetAPI(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rest := r.URL.Path[strings.Index(r.URL.Path, "runnerscalesets")+len("runnerscalesets"):]
	parts := strings.Split(strings.Trim(rest, "/"), "/")

	if parts[0] == "" { // collection
		switch r.Method {
		case http.MethodGet:
			name := r.URL.Query().Get("name")

			var items []map[string]any

			for _, ss := range s.sets {
				if name == "" || ss.Name == name {
					items = append(items, s.setJSON(ss))
				}
			}

			writeJSON(w, http.StatusOK, map[string]any{"count": len(items), "value": items})
		case http.MethodPost:
			var in struct {
				Name          string  `json:"name"`
				RunnerGroupID int     `json:"runnerGroupId"`
				Labels        []label `json:"labels"`
			}

			_ = json.NewDecoder(r.Body).Decode(&in)

			if _, dup := s.byName[in.Name]; dup {
				http.Error(w, "exists", http.StatusConflict)

				return
			}

			ss := &scaleSet{ID: s.id(), Name: in.Name, Labels: in.Labels, Group: in.RunnerGroupID, sessions: map[string]bool{}, jobs: map[int64]*job{}}
			ss.cond = sync.NewCond(&s.mu)
			s.sets[ss.ID], s.byName[ss.Name] = ss, ss.ID
			writeJSON(w, http.StatusOK, s.setJSON(ss))
		}

		return
	}

	id, _ := strconv.Atoi(parts[0])

	ss := s.sets[id]
	if ss == nil {
		http.NotFound(w, r)

		return
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, s.setJSON(ss))
		case http.MethodPatch:
			var in struct {
				Labels []label `json:"labels"`
			}

			_ = json.NewDecoder(r.Body).Decode(&in)
			ss.Labels = in.Labels
			writeJSON(w, http.StatusOK, s.setJSON(ss))
		case http.MethodDelete:
			delete(s.sets, id)
			delete(s.byName, ss.Name)
			w.WriteHeader(http.StatusNoContent)
		}

		return
	}

	switch parts[1] {
	case "sessions":
		s.sessionAPI(w, r, ss, parts)
	case "acquirejobs":
		var ids []int64

		_ = json.NewDecoder(r.Body).Decode(&ids)

		for _, rid := range ids {
			if j := ss.jobs[rid]; j != nil && j.state == "available" {
				j.state = "acquired"
			}
		}

		writeJSON(w, http.StatusOK, map[string]any{"count": len(ids), "value": ids})
	case "generatejitconfig":
		var in struct {
			Name string `json:"name"`
		}

		_ = json.NewDecoder(r.Body).Decode(&in)

		s.jitCalls++
		rn := &runner{ID: s.id(), Name: in.Name, SetID: ss.ID}
		s.runners[rn.ID], s.byRunner[rn.Name] = rn, rn.ID
		cfg := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(`{"fake-jit":"%s"}`, in.Name)))
		writeJSON(w, http.StatusOK, map[string]any{"runner": map[string]any{"id": rn.ID, "name": rn.Name, "runnerScaleSetId": ss.ID}, "encodedJITConfig": cfg})
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) sessionAPI(w http.ResponseWriter, r *http.Request, ss *scaleSet, parts []string) {
	switch r.Method {
	case http.MethodPost:
		sid := uuid.NewString()
		ss.sessions[sid] = true
		writeJSON(w, http.StatusOK, s.sessionJSON(ss, sid))
	case http.MethodPatch:
		writeJSON(w, http.StatusOK, s.sessionJSON(ss, parts[2]))
	case http.MethodDelete:
		delete(ss.sessions, parts[2])
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) sessionJSON(ss *scaleSet, sid string) map[string]any {
	return map[string]any{
		"sessionId": sid, "ownerName": "baremetal", "runnerScaleSet": s.setJSON(ss),
		"messageQueueUrl":         fmt.Sprintf("%s/queue/%d", s.URL, ss.ID),
		"messageQueueAccessToken": "queue-token", "statistics": s.stats(ss),
	}
}

// queueAPI serves GET (next message after lastMessageId; long poll) and
// DELETE (acknowledge) for a scale set's message queue.
func (s *Server) queueAPI(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	id, _ := strconv.Atoi(parts[1])

	if r.Method == http.MethodDelete {
		mid, _ := strconv.Atoi(parts[2])

		s.mu.Lock()
		defer s.mu.Unlock()

		if ss := s.sets[id]; ss != nil {
			for i, q := range ss.queue {
				if q.id == mid {
					ss.queue = append(ss.queue[:i], ss.queue[i+1:]...)
					ss.acked = append(ss.acked, mid)

					break
				}
			}
		}

		w.WriteHeader(http.StatusNoContent)

		return
	}

	last, _ := strconv.Atoi(r.URL.Query().Get("lastMessageId"))
	deadline := time.Now().Add(s.pollWait)

	for {
		s.mu.Lock()

		if s.expireNext > 0 {
			s.expireNext--
			s.mu.Unlock()
			http.Error(w, "token expired", http.StatusUnauthorized)

			return
		}

		ss := s.sets[id]
		if ss == nil {
			s.mu.Unlock()
			http.NotFound(w, r)

			return
		}

		for _, q := range ss.queue {
			if q.id > last {
				body, _ := json.Marshal(q.items)
				resp := map[string]any{"messageId": q.id, "messageType": "RunnerScaleSetJobMessages", "body": string(body), "statistics": s.stats(ss)}
				s.mu.Unlock()
				writeJSON(w, http.StatusOK, resp)

				return
			}
		}

		s.mu.Unlock()

		if time.Now().After(deadline) || r.Context().Err() != nil {
			w.WriteHeader(http.StatusAccepted)

			return
		}

		time.Sleep(10 * time.Millisecond)
	}
}

func (s *Server) agentAPI(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rest := strings.Trim(r.URL.Path[strings.Index(r.URL.Path, "agents")+len("agents"):], "/")

	switch r.Method {
	case http.MethodGet:
		name := r.URL.Query().Get("agentName")

		var items []map[string]any

		if id, ok := s.byRunner[name]; ok {
			items = append(items, map[string]any{"id": id, "name": name, "runnerScaleSetId": s.runners[id].SetID})
		}

		writeJSON(w, http.StatusOK, map[string]any{"count": len(items), "value": items})
	case http.MethodDelete:
		id, _ := strconv.Atoi(rest)

		if rn := s.runners[id]; rn != nil {
			delete(s.byRunner, rn.Name)
			delete(s.runners, id)
			s.removed = append(s.removed, id)
		}

		w.WriteHeader(http.StatusNoContent)
	}
}
