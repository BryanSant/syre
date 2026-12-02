package controller

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestProjectsBackboneRESTAndMCP(t *testing.T) {
	ctx := context.Background()
	cs := newChatServer(t)

	doJSON := func(method, path, body string) (int, []byte) {
		t.Helper()
		var rdr *strings.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		} else {
			rdr = strings.NewReader("")
		}
		req, err := http.NewRequest(method, cs.ts.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var raw jsontext.Value
		_ = json.UnmarshalRead(resp.Body, &raw)
		return resp.StatusCode, raw
	}

	// 1. Built-in default project is named "Ad-hoc".
	code, raw := doJSON(http.MethodGet, "/api/projects", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/projects = %d: %s", code, raw)
	}
	var listResp struct {
		Projects []store.Project `json:"projects"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Projects) != 1 || listResp.Projects[0].Name != "Ad-hoc" || listResp.Projects[0].SID != ids.DefaultProjectSID {
		t.Fatalf("unexpected default projects: %+v", listResp.Projects)
	}

	// 2. Case-insensitive unique project names return 409 Conflict on create & update.
	code, raw = doJSON(http.MethodPost, "/api/projects", `{"name":"Billing"}`)
	if code != http.StatusCreated {
		t.Fatalf("create Billing = %d: %s", code, raw)
	}
	var projBilling store.Project
	_ = json.Unmarshal(raw, &projBilling)

	code, _ = doJSON(http.MethodPost, "/api/projects", `{"name":"billing"}`)
	if code != http.StatusConflict {
		t.Fatalf("duplicate create billing = %d, want 409", code)
	}
	code, _ = doJSON(http.MethodPost, "/api/projects", `{"name":"AD-HOC"}`)
	if code != http.StatusConflict {
		t.Fatalf("duplicate create AD-HOC = %d, want 409", code)
	}

	code, raw = doJSON(http.MethodPost, "/api/projects", `{"name":"Core"}`)
	if code != http.StatusCreated {
		t.Fatalf("create Core = %d: %s", code, raw)
	}
	var projCore store.Project
	_ = json.Unmarshal(raw, &projCore)

	code, _ = doJSON(http.MethodPatch, "/api/projects/"+projCore.ID, `{"name":"BILLING"}`)
	if code != http.StatusConflict {
		t.Fatalf("rename Core -> BILLING = %d, want 409", code)
	}

	// 3. Chat project_id resolution: explicit, ticket, task, unambiguous path, ambiguous path, fallback, and PATCH.
	// Register worker with checkouts for path matching.
	now := time.Now().UTC()
	factsJSON, _ := json.Marshal(protocol.MachineFacts{
		Checkouts: []protocol.ReportedCheckout{
			{Path: "/work/billing-api", RemoteURL: "https://github.com/acme/billing-api.git"},
			{Path: "/work/shared-lib", RemoteURL: "https://github.com/acme/shared-lib.git"},
		},
	})
	if err := cs.st.UpsertWorker(ctx, store.Worker{
		ID: "w-1", Name: "box-1", HostGroup: "box-1", OS: "linux", Arch: "amd64",
		Status: "online", FactsJSON: string(factsJSON), LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	repoBilling := store.Repo{ID: ids.UUID(), ProjectID: projBilling.ID, Name: "billing-api", RemoteURL: "https://github.com/acme/billing-api.git"}
	if err := cs.st.CreateRepo(ctx, repoBilling); err != nil {
		t.Fatal(err)
	}
	// Shared repo registered in BOTH Billing and Core (ambiguous!).
	if err := cs.st.CreateRepo(ctx, store.Repo{ID: ids.UUID(), ProjectID: projBilling.ID, Name: "shared", RemoteURL: "https://github.com/acme/shared-lib.git"}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateRepo(ctx, store.Repo{ID: ids.UUID(), ProjectID: projCore.ID, Name: "shared", RemoteURL: "https://github.com/acme/shared-lib.git"}); err != nil {
		t.Fatal(err)
	}

	// 3a. Explicit project_id by case-insensitive name.
	code, raw = doJSON(http.MethodPost, "/api/chats", `{"title":"Explicit","project_id":"billing"}`)
	if code != http.StatusCreated {
		t.Fatalf("create explicit chat = %d: %s", code, raw)
	}
	var chatExplicit store.ChatSession
	_ = json.Unmarshal(raw, &chatExplicit)
	if chatExplicit.ProjectID != projBilling.ID {
		t.Fatalf("explicit chat project_id = %q, want %q", chatExplicit.ProjectID, projBilling.ID)
	}

	// 3b. Inherited from ticket_id.
	tkCore, err := cs.st.CreateTicket(ctx, store.Ticket{ProjectID: projCore.ID, Kind: store.TicketKindFeature, Title: "Core feat"})
	if err != nil {
		t.Fatal(err)
	}
	code, raw = doJSON(http.MethodPost, "/api/chats", `{"title":"Ticket chat","ticket_id":"`+tkCore.SID+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("create ticket chat = %d: %s", code, raw)
	}
	var chatTicket store.ChatSession
	_ = json.Unmarshal(raw, &chatTicket)
	if chatTicket.ProjectID != projCore.ID {
		t.Fatalf("ticket chat project_id = %q, want %q", chatTicket.ProjectID, projCore.ID)
	}

	// 3c. Inherited from task_id.
	if err := cs.st.CreateTask(ctx, store.Task{ID: "t-core", ProjectID: projCore.ID, WorkerID: "w-1", Agent: "claude", Workdir: "/tmp", Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	code, raw = doJSON(http.MethodPost, "/api/chats", `{"title":"Task chat","task_id":"t-core"}`)
	if code != http.StatusCreated {
		t.Fatalf("create task chat = %d: %s", code, raw)
	}
	var chatTask store.ChatSession
	_ = json.Unmarshal(raw, &chatTask)
	if chatTask.ProjectID != projCore.ID {
		t.Fatalf("task chat project_id = %q, want %q", chatTask.ProjectID, projCore.ID)
	}

	// 3d. Unambiguous cwd path match.
	code, raw = doJSON(http.MethodPost, "/api/chats", `{"title":"Path chat","worker_id":"w-1","cwd":"/work/billing-api/sub"}`)
	if code != http.StatusCreated {
		t.Fatalf("create path chat = %d: %s", code, raw)
	}
	var chatPath store.ChatSession
	_ = json.Unmarshal(raw, &chatPath)
	if chatPath.ProjectID != projBilling.ID {
		t.Fatalf("unambiguous path chat project_id = %q, want %q", chatPath.ProjectID, projBilling.ID)
	}

	// 3e. Ambiguous cwd path match falls back to Ad-hoc.
	code, raw = doJSON(http.MethodPost, "/api/chats", `{"title":"Ambiguous path","worker_id":"w-1","cwd":"/work/shared-lib/pkg"}`)
	if code != http.StatusCreated {
		t.Fatalf("create ambiguous chat = %d: %s", code, raw)
	}
	var chatAmbig store.ChatSession
	_ = json.Unmarshal(raw, &chatAmbig)
	if chatAmbig.ProjectID != store.DefaultProjectID {
		t.Fatalf("ambiguous path chat project_id = %q, want Ad-hoc (%q)", chatAmbig.ProjectID, store.DefaultProjectID)
	}

	// 3f. PATCH /api/chats/{id} updates project_id (by name, SID, or "" -> Ad-hoc) and rejects unknown.
	code, raw = doJSON(http.MethodPatch, "/api/chats/"+chatAmbig.ID, `{"project_id":"CORE"}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH chat project_id = %d: %s", code, raw)
	}
	var patchedChat store.ChatSession
	_ = json.Unmarshal(raw, &patchedChat)
	if patchedChat.ProjectID != projCore.ID {
		t.Fatalf("patched chat project_id = %q, want %q", patchedChat.ProjectID, projCore.ID)
	}
	code, _ = doJSON(http.MethodPatch, "/api/chats/"+chatAmbig.ID, `{"project_id":"no-such-project"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("PATCH unknown project_id = %d, want 400", code)
	}
	code, raw = doJSON(http.MethodPatch, "/api/chats/"+chatAmbig.ID, `{"project_id":""}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH empty project_id = %d: %s", code, raw)
	}
	_ = json.Unmarshal(raw, &patchedChat)
	if patchedChat.ProjectID != store.DefaultProjectID {
		t.Fatalf("cleared chat project_id = %q, want Ad-hoc", patchedChat.ProjectID)
	}

	// 4. Moving tickets across projects via REST PATCH /api/tickets/{id} and MCP manage_work(action=update).
	epic, err := cs.st.CreateTicket(ctx, store.Ticket{ProjectID: projBilling.ID, Kind: store.TicketKindEpic, Title: "Move Epic"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := cs.st.CreateTicket(ctx, store.Ticket{ProjectID: projBilling.ID, ParentID: epic.ID, Kind: store.TicketKindFeature, Title: "Move Child"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: child.ID, RepoID: repoBilling.ID}); err != nil {
		t.Fatal(err)
	}

	// REST move epic -> Core (by case-insensitive name).
	code, raw = doJSON(http.MethodPatch, "/api/tickets/"+epic.ID, `{"project_id":"core"}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH ticket project_id = %d: %s", code, raw)
	}
	var movedEpic store.Ticket
	_ = json.Unmarshal(raw, &movedEpic)
	if movedEpic.ProjectID != projCore.ID {
		t.Fatalf("REST moved epic project_id = %q, want %q", movedEpic.ProjectID, projCore.ID)
	}
	gotChild, _ := cs.st.GetTicket(ctx, child.ID)
	if gotChild.ProjectID != projCore.ID {
		t.Fatalf("REST moved child project_id = %q, want %q", gotChild.ProjectID, projCore.ID)
	}
	if bindings, _ := cs.st.ListTicketRepoBindings(ctx, child.ID); len(bindings) != 0 {
		t.Fatalf("child still has repo bindings after REST move: %+v", bindings)
	}

	// MCP manage_work(action=update) moves epic back to Billing using project_id (case-insensitive).
	svc := NewFleetService(cs.st, cs.h)
	if _, err := svc.ManageWork(ctx, ManageWorkInput{
		Action: "update",
		Items:  []WorkItemInput{{ID: epic.SID, ProjectID: "BILLING"}},
	}); err != nil {
		t.Fatalf("MCP manage_work(update, project_id): %v", err)
	}
	gotEpicAfterMCP, _ := cs.st.GetTicket(ctx, epic.ID)
	gotChildAfterMCP, _ := cs.st.GetTicket(ctx, child.ID)
	if gotEpicAfterMCP.ProjectID != projBilling.ID || gotChildAfterMCP.ProjectID != projBilling.ID {
		t.Fatalf("MCP move failed: epic=%s child=%s want=%s", gotEpicAfterMCP.ProjectID, gotChildAfterMCP.ProjectID, projBilling.ID)
	}
}
