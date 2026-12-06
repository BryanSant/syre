package controller

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/BryanSant/syre/internal/nowline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Background jobs (SYR-G96YR, SYR-MVBMN): an observed session's shells and jobs arrive
// apart from its status (MsgExternalSessionJobs) and are kept on its activity; a
// browser expanding a job asks its worker for the detail.

// jobDetailTimeout bounds a job detail request to the worker.
const jobDetailTimeout = 10 * time.Second

// onExternalSessionJobs puts an observed session's shells and jobs on its activity.
func (h *Hub) onExternalSessionJobs(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ExternalSessionJobs](env)
	if err != nil || p.ExternalID == "" || h.store == nil {
		return
	}
	t, err := h.store.GetExternalTask(ctx, wc.id, p.ExternalID)
	if err != nil {
		return // not reported yet: its first status report comes with the next change
	}
	if len(p.Jobs) > protocol.MaxJobs {
		p.Jobs = p.Jobs[:protocol.MaxJobs]
	}
	if len(p.ShellList) > protocol.MaxShellList {
		p.ShellList = p.ShellList[:protocol.MaxShellList]
	}
	a, ok := h.sessionActivity("task:" + t.ID)
	if !ok {
		a = protocol.SessionActivity{TaskID: t.ID, State: protocol.ActivityDone, Coarse: true, Source: protocol.ActivitySourcePassive}
		if t.Status == protocol.TaskStatusRunning {
			a.State = protocol.ActivityWorking
		}
	}
	a.WorkerID = wc.id
	a.Shells, a.ShellsBusy, a.ShellList, a.Jobs = p.Shells, p.ShellsBusy, p.ShellList, withFoldedJobs(p.Jobs, a.Jobs)
	a.At = time.Now().UTC()
	h.storeActivity(a, false)
}

// keepsDetail reports whether an activity from source says nothing about the session's
// processes, so the shells and jobs already known stay: the hub's own (from task
// status) and an observed session's status reports (its jobs come apart).
func keepsDetail(source protocol.ActivitySource) bool {
	switch source {
	case protocol.ActivitySourceHub, protocol.ActivitySourcePassive, protocol.ActivitySourceHook:
		return true
	case protocol.ActivitySourceStream, protocol.ActivitySourceLog:
	}
	return false
}

// summarizeJobs sets each shell job's readable line (internal/nowline), as for shells.
func summarizeJobs(jobs []protocol.BackgroundJob, dir string) []protocol.BackgroundJob {
	if len(jobs) == 0 {
		return jobs
	}
	out := make([]protocol.BackgroundJob, len(jobs))
	for i, j := range jobs {
		if j.Command != "" {
			j.Command = oneLine(j.Command, 300)
			j.Summary = nowline.Summarize("Bash", "Run: "+j.Command, nowline.Context{Dir: dir})
		}
		j.Title, j.Label = oneLine(j.Title, 160), oneLine(j.Label, 160)
		out[i] = j
	}
	return out
}

// JobDetail asks the worker running task's observed session for one job's detail.
func (h *Hub) JobDetail(ctx context.Context, taskID, jobID string) (protocol.JobDetail, error) {
	t, err := h.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.JobDetail{}, err
	}
	if t.ExternalID == "" || t.Origin != protocol.TaskOriginExternal {
		return protocol.JobDetail{JobID: jobID, Reason: "Syre shows the detail of jobs in sessions started outside it; this one's are in its terminal."}, nil
	}
	if !h.IsWorkerConnected(t.WorkerID) {
		return protocol.JobDetail{JobID: jobID, Reason: h.workerLabel(ctx, t.WorkerID) + " isn't connected, so the job's detail can't be read now."}, nil
	}
	rctx, cancel := context.WithTimeout(ctx, jobDetailTimeout)
	defer cancel()
	env, err := h.RequestWorker(rctx, t.WorkerID, protocol.MsgJobDetail, protocol.JobDetailRequest{ExternalID: t.ExternalID, JobID: jobID})
	if err != nil {
		return protocol.JobDetail{JobID: jobID, Reason: "The machine didn't answer: " + err.Error()}, nil
	}
	return protocol.DecodePayload[protocol.JobDetail](env)
}

// ChatJobDetail asks the worker running chatID for one background job's detail.
func (h *Hub) ChatJobDetail(ctx context.Context, chatID, jobID string) (protocol.JobDetail, error) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return protocol.JobDetail{}, err
	}
	if cs.WorkerID == "" || !h.IsWorkerConnected(cs.WorkerID) {
		return protocol.JobDetail{JobID: jobID, Reason: h.workerLabel(ctx, cs.WorkerID) + " isn't connected, so the job's detail can't be read now."}, nil
	}
	rctx, cancel := context.WithTimeout(ctx, jobDetailTimeout)
	defer cancel()
	env, err := h.RequestWorker(rctx, cs.WorkerID, protocol.MsgJobDetail, protocol.JobDetailRequest{ChatID: chatID, JobID: jobID})
	if err != nil {
		return protocol.JobDetail{JobID: jobID, Reason: "The machine didn't answer: " + err.Error()}, nil
	}
	return protocol.DecodePayload[protocol.JobDetail](env)
}

// handleJobDetail serves GET /api/tasks/{id}/jobs/{job}: one background job's detail.
func (s *Server) handleJobDetail(w http.ResponseWriter, r *http.Request) {
	res, err := s.hub.JobDetail(r.Context(), r.PathValue("id"), r.PathValue("job"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
	case err != nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusOK, res)
	}
}

// handleChatJobDetail serves GET /api/chats/{id}/jobs/{job}: one background job's detail
// for a Syre-owned agent chat.
func (s *Server) handleChatJobDetail(w http.ResponseWriter, r *http.Request) {
	res, err := s.hub.ChatJobDetail(r.Context(), r.PathValue("id"), r.PathValue("job"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "chat not found"})
	case err != nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusOK, res)
	}
}
