package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
)

// GitLabRepository 定義與 GitLab 交互的介面 (Port)
type GitLabRepository interface {
	FetchPendingTodos(ctx context.Context) ([]Todo, error)
	MarkTodoAsDone(ctx context.Context, todoID int) error
	GetUsername(ctx context.Context) (string, error)
	FetchMergeRequestPipelines(ctx context.Context, projectPath string, mrIID int) ([]Pipeline, error)
	FetchMergeRequestNotes(ctx context.Context, projectPath string, mrIID int) ([]Note, error)
}

// WorkspaceRepository 定義本地工作區管理的介面 (Port)
type WorkspaceRepository interface {
	FindLocalPath(ctx context.Context, projectPath string) (string, error)
}

// OrchestratorService 負責協調任務排程的核心業務邏輯
type OrchestratorService struct {
	gitlabRepo     GitLabRepository
	workspaceRepo  WorkspaceRepository
	dispatcher     TaskDispatcher
	checkCISuccess bool
	mu             sync.RWMutex
	inFlightMu     sync.Mutex
	inFlight       map[inFlightKey]string
}

// inFlightKey 識別某個 Agent 正在處理的 MR，用來避免同一張 MR 被 pool 中的另一個 Session 重複處理
type inFlightKey struct {
	agentID string
	project string
	mrIID   int
}

func NewOrchestratorService(gl GitLabRepository, ws WorkspaceRepository, dispatcher TaskDispatcher) *OrchestratorService {
	return &OrchestratorService{
		gitlabRepo:    gl,
		workspaceRepo: ws,
		dispatcher:    dispatcher,
		inFlight:      make(map[inFlightKey]string),
	}
}

func NewOrchestratorServiceWithDispatcher(gl GitLabRepository, ws WorkspaceRepository, dispatcher TaskDispatcher) *OrchestratorService {
	return &OrchestratorService{
		gitlabRepo:    gl,
		workspaceRepo: ws,
		dispatcher:    dispatcher,
		inFlight:      make(map[inFlightKey]string),
	}
}

func (s *OrchestratorService) SetCheckCISuccess(val bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkCISuccess = val
}

func (s *OrchestratorService) CheckCISuccess() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.checkCISuccess
}

// ScanAndAssign 針對特定的 Agent 執行掃描，並將任務分派給該 Agent Session pool 中閒置的 Session
func (s *OrchestratorService) ScanAndAssign(ctx context.Context, col CollaboratorConfig, repo GitLabRepository, allowedProjects, allowedAuthors []string, gitlabToken string) error {
	agentID := col.ID
	role := col.EffectiveRole()
	sessions := col.SessionNames()
	slog.Debug("Scanning GitLab Todos", "agent_id", agentID)
	todos, err := repo.FetchPendingTodos(ctx)
	if err != nil {
		return fmt.Errorf("fetch todos failed: %w", err)
	}

	if len(todos) == 0 {
		slog.Info("Scan complete: 0 pending Todos found", "agent_id", agentID)
		return nil
	}

	slog.Info("Pending Todos found", "agent_id", agentID, "count", len(todos))

	type mrKey struct {
		project string
		mrIID   int
	}
	dispatchedMRs := make(map[mrKey]bool)
	evaluatedMRs := make(map[mrKey]bool)
	// CAO 的終端狀態在送出任務後不會立即轉為忙碌，因此本輪已派發過的 Session 也視為不可用
	unavailable := make(map[string]bool)
	isBusy := func(session string) bool {
		if unavailable[session] {
			return true
		}
		if s.dispatcher == nil {
			return false
		}
		busy, err := s.dispatcher.IsBusy(ctx, session)
		if err == nil && busy {
			unavailable[session] = true
			return true
		}
		return false
	}
	pickIdleSession := func() string {
		for _, session := range sessions {
			if !isBusy(session) {
				return session
			}
		}
		return ""
	}

	for _, todo := range todos {
		mr := todo.MergeRequest
		projectPath := todo.Project
		key := mrKey{project: projectPath, mrIID: mr.IID}

		if strings.ToLower(mr.State) != "opened" {
			slog.Info("Cleaning up non-opened MR Todo", "todo_id", todo.ID, "mr_iid", mr.IID, "project", projectPath, "state", mr.State)
			_ = repo.MarkTodoAsDone(ctx, todo.ID)
			continue
		}

		if dispatchedMRs[key] {
			slog.Info("MR already dispatched in current batch, marking duplicate todo as done", "todo_id", todo.ID, "mr_iid", mr.IID)
			_ = repo.MarkTodoAsDone(ctx, todo.ID)
			continue
		}

		if evaluatedMRs[key] {
			continue
		}
		evaluatedMRs[key] = true

		if !s.isAllowed(projectPath, allowedProjects) {
			slog.Info("Skipping Todo: project not allowed", "todo_id", todo.ID, "project", projectPath)
			continue
		}

		if !s.isAllowed(mr.Author, allowedAuthors) {
			slog.Info("Skipping Todo: author not allowed", "todo_id", todo.ID, "mr_iid", mr.IID, "author", mr.Author)
			continue
		}

		flightKey := inFlightKey{agentID: agentID, project: projectPath, mrIID: mr.IID}
		if session, ok := s.inFlightSession(flightKey); ok {
			if isBusy(session) {
				slog.Info("MR is still being handled by another session, postponing", "agent_id", agentID, "mr_iid", mr.IID, "session", session)
				continue
			}
			s.clearInFlight(flightKey)
		}

		targetSession := pickIdleSession()
		if targetSession == "" {
			slog.Info("All agent sessions are busy, postponing MR", "agent_id", agentID, "mr_iid", mr.IID)
			continue
		}

		var latestStatus string
		if s.CheckCISuccess() {
			pipelines, err := repo.FetchMergeRequestPipelines(ctx, projectPath, mr.IID)
			if err != nil {
				slog.Error("Failed to fetch pipelines for MR", "project", projectPath, "mr_iid", mr.IID, "error", err)
				continue
			}
			if len(pipelines) > 0 {
				latestStatus = pipelines[0].Status
			}
		}

		if isCIPendingOrRunning(latestStatus) {
			slog.Info("CI pipeline is running/pending, skipping assignment", "mr_iid", mr.IID, "status", latestStatus)
			continue
		}

		ciFailed := isCIFailed(latestStatus)

		if role == RoleReviewer && ciFailed {
			slog.Info("CI pipeline failed, skipping reviewer assignment", "mr_iid", mr.IID, "status", latestStatus)
			continue
		}

		isCiRepairTask := false
		if role == RoleCoder {
			if ciFailed {
				isCiRepairTask = true
			} else {
				notes, err := repo.FetchMergeRequestNotes(ctx, projectPath, mr.IID)
				if err != nil {
					slog.Error("Failed to fetch notes for coder Todo", "mr_iid", mr.IID, "error", err)
					continue
				}
				if !hasRequestedChanges(notes) {
					if err := repo.MarkTodoAsDone(ctx, todo.ID); err != nil {
						slog.Error("Failed to mark coder Todo as done", "todo_id", todo.ID, "error", err)
					}
					continue
				}
			}
		}

		// Reviewer 僅透過 GitLab API 審查 MR，只有需要修改程式的 Agent 才需要本機 Repo
		var localPath string
		if role != RoleReviewer {
			localPath, err = s.workspaceRepo.FindLocalPath(ctx, projectPath)
			if err != nil {
				slog.Error("Error locating local workspace", "project", projectPath, "error", err)
				continue
			}
		}

		if s.dispatcher != nil {
			var instruction string
			if role == RoleReviewer {
				instruction = fmt.Sprintf("請開始評審 Merge Request %d。網址為：%s", mr.IID, mr.WebURL)
				if len(col.ReviewWorkers) > 0 {
					instruction += fmt.Sprintf("。交叉審查請派出以下 Reviewer：%s", strings.Join(col.ReviewWorkers, "、"))
				}
			} else if isCiRepairTask {
				instruction = fmt.Sprintf("CI 建置/測試失敗 (Pipeline 狀態: %s)，請檢查 CI 錯誤日誌並於同一個 Merge Request 分支完成修正，完成後發表以「## 修正回覆」開頭的留言。Merge Request %d。網址為：%s", latestStatus, mr.IID, mr.WebURL)
			} else {
				instruction = fmt.Sprintf("請閱讀最新的審查結論，於同一個 Merge Request 分支完成修正，並發表以「## 修正回覆」開頭的留言。Merge Request %d。網址為：%s", mr.IID, mr.WebURL)
			}
			if localPath != "" {
				instruction += fmt.Sprintf("。本機專案目錄：%s，請先切換至此目錄再進行修改。", localPath)
			}

			err := s.dispatcher.DispatchTask(ctx, DispatchTaskInput{
				AgentID:        agentID,
				Workspace:      localPath,
				Instruction:    instruction,
				MRIID:          mr.IID,
				MRWebURL:       mr.WebURL,
				CaoSessionName: targetSession,
				GitLabToken:    gitlabToken,
			})
			if err != nil {
				slog.Error("Failed to dispatch task via TaskDispatcher", "agent_id", agentID, "mr_iid", mr.IID, "session", targetSession, "error", err)
			} else {
				slog.Info("Successfully dispatched task via TaskDispatcher", "agent_id", agentID, "mr_iid", mr.IID, "session", targetSession)
				dispatchedMRs[key] = true
				unavailable[targetSession] = true
				s.markInFlight(flightKey, targetSession)
				if err := repo.MarkTodoAsDone(ctx, todo.ID); err != nil {
					slog.Error("Failed to mark Todo as done after dispatch", "todo_id", todo.ID, "error", err)
				} else {
					slog.Info("Marked Todo as done in GitLab", "todo_id", todo.ID, "mr_iid", mr.IID)
				}
			}
		} else {
			slog.Info("Mock mode: task assignment", "agent_id", agentID, "mr_iid", mr.IID, "workspace", localPath)
			dispatchedMRs[key] = true
		}
	}

	return nil
}

func (s *OrchestratorService) inFlightSession(key inFlightKey) (string, bool) {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	session, ok := s.inFlight[key]
	return session, ok
}

func (s *OrchestratorService) markInFlight(key inFlightKey, session string) {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	s.inFlight[key] = session
}

func (s *OrchestratorService) clearInFlight(key inFlightKey) {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	delete(s.inFlight, key)
}

func hasRequestedChanges(notes []Note) bool {
	latestID := 0
	latestConclusion := ""
	for _, note := range notes {
		if note.ID > latestID && (strings.HasPrefix(note.Body, "## 審查結論") || strings.HasPrefix(note.Body, "### 結論")) {
			latestID = note.ID
			latestConclusion = note.Body
		}
	}
	// 若尚未發起過審查結論 (如一般標註 @coder 留言)，預設允許 Coder 進行處理
	if latestConclusion == "" {
		return true
	}
	return strings.Contains(latestConclusion, "需修改後再審")
}

func (s *OrchestratorService) isAllowed(target string, allowedList []string) bool {
	if len(allowedList) == 0 {
		return true
	}
	target = strings.ToLower(strings.TrimSpace(target))
	for _, a := range allowedList {
		if strings.ToLower(strings.TrimSpace(a)) == target {
			return true
		}
	}
	return false
}

func isCIFailed(status string) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	return s == "failed" || s == "canceled"
}

func isCIPendingOrRunning(status string) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	switch s {
	case "running", "pending", "created", "manual", "preparing", "scheduled", "waiting_for_resource":
		return true
	default:
		return false
	}
}
