package fakegithub

import (
	"fmt"
	"sync/atomic"
	"time"
)

var requestSeq atomic.Int64

// QueueJob makes a job available to the scale set and returns its request ID.
// The controller will acquire it, which makes it count in TotalAssignedJobs.
func (s *Server) QueueJob(scaleSetName string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	ss := s.sets[s.byName[scaleSetName]]
	if ss == nil {
		panic("fakegithub: unknown scale set " + scaleSetName)
	}

	rid := requestSeq.Add(1)
	ss.jobs[rid] = &job{reqID: rid, state: "available"}
	s.enqueue(ss, map[string]any{
		"messageType": "JobAvailable", "runnerRequestId": rid, "repositoryName": s.Repo, "ownerName": s.Owner,
		"jobId": fmt.Sprint("job-", rid), "acquireJobUrl": s.URL + "/acquire", "requestLabels": []string{scaleSetName},
	})

	return rid
}

// StartJob marks the job as running on runnerName (as GitHub does once a
// registered runner picks it up) and sends JobStarted.
func (s *Server) StartJob(scaleSetName string, reqID int64, runnerName string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ss := s.sets[s.byName[scaleSetName]]
	if j := ss.jobs[reqID]; j != nil {
		j.state, j.runner = "running", runnerName
		s.enqueue(ss, map[string]any{
			"messageType": "JobStarted", "runnerRequestId": reqID, "runnerName": runnerName, "runnerId": s.byRunner[runnerName],
			"repositoryName": s.Repo, "ownerName": s.Owner, "jobId": fmt.Sprint("job-", reqID),
		})
	}
}

// CompleteJob finishes the job and sends JobCompleted. GitHub also removes the
// ephemeral runner's registration when it finishes.
func (s *Server) CompleteJob(scaleSetName string, reqID int64, result string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ss := s.sets[s.byName[scaleSetName]]
	if j := ss.jobs[reqID]; j != nil {
		runnerName := j.runner
		j.state = "done"

		s.enqueue(ss, map[string]any{
			"messageType": "JobCompleted", "runnerRequestId": reqID, "runnerName": runnerName, "result": result,
			"repositoryName": s.Repo, "ownerName": s.Owner, "jobId": fmt.Sprint("job-", reqID),
		})

		if id, ok := s.byRunner[runnerName]; ok {
			delete(s.byRunner, runnerName)
			delete(s.runners, id)
		}
	}
}

func (s *Server) enqueue(ss *scaleSet, item map[string]any) {
	ss.nextMsg++
	ss.queue = append(ss.queue, &queued{id: ss.nextMsg, items: []map[string]any{item}})
}

// FailNext makes the next n requests whose path contains substr fail with 503.
func (s *Server) FailNext(substr string, n int) {
	s.mu.Lock()
	s.fault[substr] = n
	s.mu.Unlock()
}

// ExpireQueueToken makes the next n message polls answer 401 (expired session
// token), forcing the SDK's session refresh path.
func (s *Server) ExpireQueueToken(n int) {
	s.mu.Lock()
	s.expireNext = n
	s.mu.Unlock()
}

// Snapshot is a consistent view for assertions.
type Snapshot struct {
	ScaleSets     map[string]int // name → ID
	JITCalls      int
	Registered    []string // names of currently registered runners
	RemovedIDs    []int
	Assigned      map[string]int // scale set name → TotalAssignedJobs
	Acked         map[string]int // scale set name → number of acked messages
	OpenSessions  map[string]int
	Labels        map[string][]string
	Acquired      int
	QueuedMessage map[string]int
}

// Snapshot returns the current state.
func (s *Server) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	sn := Snapshot{ScaleSets: map[string]int{}, Assigned: map[string]int{}, Acked: map[string]int{}, OpenSessions: map[string]int{},
		Labels: map[string][]string{}, QueuedMessage: map[string]int{}, JITCalls: s.jitCalls, RemovedIDs: append([]int(nil), s.removed...)}

	for name, id := range s.byName {
		ss := s.sets[id]
		sn.ScaleSets[name] = id
		sn.Assigned[name] = s.stats(ss)["totalAssignedJobs"]
		sn.Acked[name] = len(ss.acked)
		sn.OpenSessions[name] = len(ss.sessions)
		sn.QueuedMessage[name] = len(ss.queue)

		for _, l := range ss.Labels {
			sn.Labels[name] = append(sn.Labels[name], l.Name)
		}
	}

	for name := range s.byRunner {
		sn.Registered = append(sn.Registered, name)
	}

	return sn
}

// SetPollWait changes how long a message poll blocks before answering 202.
func (s *Server) SetPollWait(d time.Duration) {
	s.mu.Lock()
	s.pollWait = d
	s.mu.Unlock()
}
