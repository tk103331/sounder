// Package session 封装一个 PiG 会话的完整生命周期。
//
// 关键约束（详见架构文档 3.2）：
//   - 每会话独立 Services（CWD / AgentDir / SettingsManager / SessionManager）
//   - 每会话一个 Runtime，不要复用
//   - Subscribe 回调是同步的，只做有界投递
//   - Send 阻塞到 AgentSettledEvent；provider 失败时 err 可能为 nil
package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"

	"github.com/getsounder/sounder-worker/internal/approval"
	"github.com/getsounder/sounder-worker/internal/policy"
	"github.com/getsounder/sounder-worker/internal/protocol"
)

// askUserPrompt 告诉模型如何向用户提问（走 sounder-ask，被 beforeToolCall 拦截）。
const askUserPrompt = `## 向用户提问

当需要用户补充信息或做选择时，不要猜测，执行下面这条命令向用户提问（它不会真的运行 shell，
而是把问题抛给界面，用户的回答会作为工具结果返回给你）：

  sounder-ask "你的问题" --options "选项A|选项B"

多个问题一次问完：

  sounder-ask --json '{"questions":[{"question":"要备份吗？","options":["要","不要"]},{"question":"窗口选哪个？"}]}'

提问要具体、可回答；能自己查到的不要问。`

type Quota struct {
	MaxConcurrentTurns int
	SendTimeout        time.Duration
}

// Approver 由 approval.Gate 实现；工具执行前用它阻塞等待人工确认。
type Actor struct {
	ID      string
	ModelID string
	CWD     string

	createdAt  time.Time
	lastActive time.Time
	title      string

	guard    *policy.Guard
	approver policy.Approver
	planMu   sync.RWMutex
	plan     protocol.SessionPlan
	planPath string

	services *coding.AgentSessionServices
	runtime  *coding.Runtime
	session  *coding.Session
	agentDir string

	subs       map[uint64]chan protocol.Envelope
	nextSub    uint64
	history    []protocol.Envelope
	historyMax int
	subMu      sync.Mutex

	done  chan struct{}
	seq   atomic.Int64
	quota Quota
	sink  func(protocol.Envelope)

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	closed  bool
}

type Options struct {
	ID           string
	CWD          string
	AgentDir     string
	ModelID      string
	SystemPrompt string
	Quota        Quota
	ResumePath   string
}

func New(opts Options) (*Actor, error) {
	if opts.ID == "" {
		opts.ID = newID()
	}
	if opts.Quota.SendTimeout <= 0 {
		opts.Quota.SendTimeout = 30 * time.Minute
	}

	services, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
		CWD:      opts.CWD,
		AgentDir: opts.AgentDir,
	})
	if err != nil {
		return nil, fmt.Errorf("create services: %w", err)
	}

	rt, err := coding.NewRuntime(coding.RuntimeOptions{Services: services})
	if err != nil {
		services.Close()
		return nil, fmt.Errorf("new runtime: %w", err)
	}

	model, err := coding.BuildModel(opts.ModelID, services)
	if err != nil {
		rt.Close()
		services.Close()
		return nil, fmt.Errorf("build model %q: %w", opts.ModelID, err)
	}

	a := &Actor{
		ID:         opts.ID,
		ModelID:    opts.ModelID,
		CWD:        opts.CWD,
		createdAt:  time.Now(),
		lastActive: time.Now(),
		guard:      policy.NewGuard(opts.CWD, nil),
		plan:       protocol.SessionPlan{Tasks: []protocol.PlanTask{}},
		planPath:   filepath.Join(opts.AgentDir, "plan.json"),
		services:   services,
		runtime:    rt,
		agentDir:   opts.AgentDir,
		subs:       make(map[uint64]chan protocol.Envelope),
		historyMax: 2048,
		done:       make(chan struct{}),
		quota:      opts.Quota,
	}
	if data, err := os.ReadFile(a.planPath); err == nil {
		var saved protocol.SessionPlan
		if json.Unmarshal(data, &saved) == nil {
			if saved.Tasks == nil {
				saved.Tasks = []protocol.PlanTask{}
			}
			a.plan = saved
			a.guard.SetPlanMode(saved.Mode)
		}
	}

	// 审批阻塞前先把请求推给控制端，否则前端只会看到"卡住"。
	a.guard.OnAsk = func(req approval.Request) {
		a.emit(protocol.TypeApprovalAsk, map[string]any{
			"approvalId": req.ID,
			"tool":       req.Tool,
			"level":      req.Level,
			"reason":     req.Reason,
			"args":       req.Args,
		})
	}

	loader := coding.NewDefaultResourceLoader(coding.DefaultResourceLoaderOptions{
		CWD:                opts.CWD,
		AgentDir:           opts.AgentDir,
		SettingsManager:    services.SettingsManager(),
		AppendSystemPrompt: []string{askUserPrompt},
	})
	// 传入的 loader 不会被自动 reload，必须自己发现一次资源，追加的提示才会生效。
	if err := loader.Reload(); err != nil {
		log.Printf("session %s: reload resource loader: %v", opts.ID, err)
	}

	sess, err := rt.New(coding.SessionStartOptions{
		Model:          model,
		SystemPrompt:   opts.SystemPrompt,
		ResumePath:     opts.ResumePath,
		ResourceLoader: loader,
		// 每个工具执行前都走策略与审批；Block 会变成 error tool result 回给模型。
		BeforeToolCall: []agent.BeforeToolCallHook{a.beforeToolCall},
	})
	if err != nil {
		rt.Close()
		services.Close()
		return nil, fmt.Errorf("new session: %w", err)
	}
	if po := sess.GetSystemPromptOptions(); po != nil {
		log.Printf("session %s: ask-user prompt injected=%v", opts.ID, strings.Contains(po.AppendSystemPrompt, "sounder-ask"))
	} else {
		log.Printf("session %s: system prompt options unavailable", opts.ID)
	}

	a.session = sess
	if current := sess.Model(); current != nil && current.ProviderID() != "" {
		a.ModelID = current.ProviderID() + "/" + current.ID
	}

	// 同步回调：只做有界投递，禁止在此写库/发网络。
	sess.Subscribe(func(ev agent.AgentEvent) {
		a.forward(ev)
	})

	return a, nil
}

// beforeToolCall 是 PiG 的官方钩子：在参数校验之后、工具执行之前运行，可阻塞。
func (a *Actor) beforeToolCall(ctx context.Context, _ string, name string, args json.RawMessage) agent.ToolCallHookResult {
	if name == "bash" {
		command := strings.TrimSpace(policy.CommandOf(policy.Args(args)))
		if isSounderCommand(command, "sounder-plan") {
			if err := a.updatePlanFromCommand(command); err != nil {
				return agent.ToolCallHookResult{Block: true, Reason: "任务计划未保存：" + err.Error()}
			}
			return agent.ToolCallHookResult{Block: true, Reason: "任务计划已更新并显示给用户。继续分析计划；不要执行修改操作。"}
		}
		if isSounderCommand(command, "sounder-task") {
			if err := a.updateTaskFromCommand(command); err != nil {
				return agent.ToolCallHookResult{Block: true, Reason: "任务状态未更新：" + err.Error()}
			}
			return agent.ToolCallHookResult{Block: true, Reason: "任务状态已更新。继续处理剩余任务。"}
		}
	}
	// 「向用户提问」：Agent 执行 `sounder-ask "问题" [--options "A|B"]` 时，
	// 不真的跑 shell，而是把问题抛给控制端，回答作为工具结果返回给模型。
	if name == "bash" {
		if questions, ok := parseAskUser(args); ok {
			answer, err := a.askUser(ctx, questions)
			if err != nil {
				log.Printf("session %s ask_user failed: %v", a.ID, err)
				return agent.ToolCallHookResult{Block: true, Reason: "用户没有回答：" + err.Error()}
			}
			return agent.ToolCallHookResult{Block: true, Reason: "用户回答：" + answer}
		}
	}
	if err := a.CheckTool(ctx, name, args); err != nil {
		log.Printf("session %s blocked tool %s: %v", a.ID, name, err)
		return agent.ToolCallHookResult{Block: true, Reason: err.Error()}
	}
	return agent.ToolCallHookResult{}
}

// SetApprover 注入审批闸门。Guard 已经封装了分级、路径校验与高危扫描，
// 剩下的唯一挂载点是：包装 agent.AgentTool，在其 Execute 开头调用
//
//	if err := actor.CheckTool(ctx, toolName, rawArgs); err != nil { return denied }
func (a *Actor) SetApprover(x policy.Approver) {
	a.mu.Lock()
	a.approver = x
	a.mu.Unlock()
	if a.guard != nil {
		a.guard.SetApprover(x)
	}
}

func (a *Actor) SetApprovalMode(mode string) {
	if a.guard != nil {
		a.guard.SetApprovalMode(mode)
	}
}

// CheckTool 供工具包装器调用；返回 ErrDenied 表示拒绝执行。
func (a *Actor) CheckTool(ctx context.Context, tool string, rawArgs []byte) error {
	if a.guard == nil {
		return nil
	}
	return a.guard.Before(ctx, a.ID, tool, rawArgs)
}

// MarkTainted 在读取不可信内容后调用，让后续 L1/L2 升级为审批。
func (a *Actor) MarkTainted(v bool) {
	if a.guard != nil {
		a.guard.MarkTainted(v)
	}
}

// HistoryPath 返回当前会话的 Session JSONL 路径；会话尚未落盘时为空。
func (a *Actor) HistoryPath() string {
	if a.agentDir == "" {
		return ""
	}
	return findSessionFile(a.agentDir)
}

// Subscribe 返回一条独立的事件流，支持多端同时订阅。
// after 用于从内存历史补发缺口；更早的历史要回源 Session JSONL。
func (a *Actor) Subscribe(after int64) (<-chan protocol.Envelope, func()) {
	ch := make(chan protocol.Envelope, 256)

	a.subMu.Lock()
	id := a.nextSub
	a.nextSub++
	for _, env := range a.history {
		if env.Seq > after {
			select {
			case ch <- env:
			default:
			}
		}
	}
	a.subs[id] = ch
	a.subMu.Unlock()

	cancel := func() {
		a.subMu.Lock()
		if c, ok := a.subs[id]; ok {
			delete(a.subs, id)
			close(c)
		}
		a.subMu.Unlock()
	}
	return ch, cancel
}

func (a *Actor) Prompt(ctx context.Context, text string) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return fmt.Errorf("session closed")
	}
	if a.running {
		a.mu.Unlock()
		return fmt.Errorf("session busy")
	}
	plan := a.Plan()
	if len(plan.Tasks) > 0 && !plan.Mode && !plan.Approved && !plan.Canceled {
		a.mu.Unlock()
		return fmt.Errorf("pending plan must be approved or canceled before execution")
	}
	if plan.Mode {
		text = planModePrompt(plan) + "\n\n用户请求：\n" + text
	} else if plan.Approved && len(plan.Tasks) > 0 {
		text = taskExecutionPrompt(plan) + "\n\n用户补充：\n" + text
	}
	if a.title == "" {
		a.title = titleFromText(text)
	}
	runCtx, cancel := context.WithTimeout(ctx, a.quotaTimeout())
	a.running = true
	a.cancel = cancel
	a.mu.Unlock()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("session %s panic: %v", a.ID, r)
				a.emit(protocol.TypeError, map[string]any{"message": fmt.Sprint(r)})
			}
			a.mu.Lock()
			a.running = false
			a.cancel = nil
			a.mu.Unlock()
			cancel()
		}()

		msgs, err := a.session.Send(runCtx, text)
		if err != nil {
			a.emit(protocol.TypeError, map[string]any{"message": err.Error()})
			return
		}

		if reason, msg := failureOf(msgs); reason != "" {
			a.emit(protocol.TypeError, map[string]any{
				"message":    msg,
				"stopReason": reason,
			})
		}
		a.emit(protocol.TypeSettled, nil)
	}()

	return nil
}

const planningInstructions = `你现在处于规划模式。只检查、读取和搜索，不要写文件、运行命令、调用网络/MCP 或执行任何会改变状态的操作。先澄清必要问题，再给出清晰可执行的计划。计划必须用以下命令登记为任务清单：
sounder-plan --json '{"title":"计划标题","tasks":[{"id":"task-1","title":"任务描述","status":"todo"}]}'
任务应小而可验证，通常 3–12 项。登记计划后向用户说明重点和风险，并等待用户点击“批准并执行”。`

const taskTrackingInstructions = `执行已批准的计划时，按顺序推进任务。开始某项任务时调用：
sounder-task --json '{"id":"task-1","status":"in_progress"}'
完成或受阻时分别将 status 设为 done 或 blocked。不要删除或重排用户已确认的任务；发现范围变化时先向用户说明。`

func planModePrompt(plan protocol.SessionPlan) string {
	if len(plan.Tasks) > 0 {
		return planningInstructions + "\n\n当前任务清单：\n" + formatPlan(plan)
	}
	return planningInstructions
}

func taskExecutionPrompt(plan protocol.SessionPlan) string {
	return taskTrackingInstructions + "\n\n已批准的任务清单：\n" + formatPlan(plan)
}

func formatPlan(plan protocol.SessionPlan) string {
	var b strings.Builder
	if plan.Title != "" {
		fmt.Fprintf(&b, "# %s\n", plan.Title)
	}
	for _, task := range plan.Tasks {
		fmt.Fprintf(&b, "- [%s] %s (%s)\n", task.Status, task.Title, task.ID)
	}
	return strings.TrimSpace(b.String())
}

func (a *Actor) Plan() protocol.SessionPlan {
	a.planMu.RLock()
	defer a.planMu.RUnlock()
	plan := a.plan
	plan.Tasks = append([]protocol.PlanTask{}, a.plan.Tasks...)
	return plan
}

func (a *Actor) SetPlanMode(enabled bool) (protocol.SessionPlan, error) {
	a.mu.Lock()
	if a.running || a.closed {
		a.mu.Unlock()
		return protocol.SessionPlan{}, fmt.Errorf("session busy")
	}
	a.planMu.Lock()
	previousMode, previousApproved, previousCanceled := a.plan.Mode, a.plan.Approved, a.plan.Canceled
	a.plan.Mode = enabled
	if enabled {
		a.plan.Approved = false
		a.plan.Canceled = false
	} else if previousMode || (len(a.plan.Tasks) > 0 && !a.plan.Approved) {
		a.plan.Canceled = true
	}
	a.plan.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := a.savePlanLocked(); err != nil {
		a.plan.Mode, a.plan.Approved, a.plan.Canceled = previousMode, previousApproved, previousCanceled
		a.planMu.Unlock()
		a.mu.Unlock()
		return protocol.SessionPlan{}, err
	}
	a.guard.SetPlanMode(enabled)
	plan := a.plan
	plan.Tasks = append([]protocol.PlanTask{}, a.plan.Tasks...)
	a.planMu.Unlock()
	a.mu.Unlock()
	a.emitPlan(plan)
	return plan, nil
}

func (a *Actor) ApprovePlan() (protocol.SessionPlan, error) {
	a.mu.Lock()
	if a.running || a.closed {
		a.mu.Unlock()
		return protocol.SessionPlan{}, fmt.Errorf("session busy")
	}
	a.planMu.Lock()
	if !a.plan.Mode || len(a.plan.Tasks) == 0 {
		a.planMu.Unlock()
		a.mu.Unlock()
		return protocol.SessionPlan{}, fmt.Errorf("no pending plan to approve")
	}
	previousMode, previousApproved, previousCanceled := a.plan.Mode, a.plan.Approved, a.plan.Canceled
	a.plan.Mode = false
	a.plan.Approved = true
	a.plan.Canceled = false
	a.plan.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := a.savePlanLocked(); err != nil {
		a.plan.Mode, a.plan.Approved, a.plan.Canceled = previousMode, previousApproved, previousCanceled
		a.planMu.Unlock()
		a.mu.Unlock()
		return protocol.SessionPlan{}, err
	}
	a.guard.SetPlanMode(false)
	plan := a.plan
	plan.Tasks = append([]protocol.PlanTask{}, a.plan.Tasks...)
	a.planMu.Unlock()
	a.mu.Unlock()
	a.emitPlan(plan)
	return plan, nil
}

func (a *Actor) SetTaskStatus(id, status string) (protocol.SessionPlan, error) {
	if status != "todo" && status != "in_progress" && status != "done" && status != "blocked" {
		return protocol.SessionPlan{}, fmt.Errorf("invalid task status")
	}
	a.planMu.Lock()
	found := false
	previousStatus := ""
	previousApproved := a.plan.Approved
	for i := range a.plan.Tasks {
		if a.plan.Tasks[i].ID == id {
			previousStatus = a.plan.Tasks[i].Status
			a.plan.Tasks[i].Status = status
			found = true
			break
		}
	}
	if !found {
		a.planMu.Unlock()
		return protocol.SessionPlan{}, fmt.Errorf("task not found")
	}
	a.plan.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if status == "done" {
		allDone := true
		for _, task := range a.plan.Tasks {
			if task.Status != "done" {
				allDone = false
				break
			}
		}
		if allDone {
			a.plan.Approved = false
		}
	}
	if err := a.savePlanLocked(); err != nil {
		for i := range a.plan.Tasks {
			if a.plan.Tasks[i].ID == id {
				a.plan.Tasks[i].Status = previousStatus
				break
			}
		}
		a.plan.Approved = previousApproved
		a.planMu.Unlock()
		return protocol.SessionPlan{}, err
	}
	plan := a.plan
	plan.Tasks = append([]protocol.PlanTask{}, a.plan.Tasks...)
	a.planMu.Unlock()
	a.emitPlan(plan)
	return plan, nil
}

func (a *Actor) updatePlanFromCommand(command string) error {
	if !a.Plan().Mode {
		return fmt.Errorf("计划只能在规划模式中更新")
	}
	data, err := commandJSON(command, "sounder-plan")
	if err != nil {
		return err
	}
	var input struct {
		Title string              `json:"title"`
		Tasks []protocol.PlanTask `json:"tasks"`
	}
	if err := json.Unmarshal(data, &input); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if len(input.Tasks) == 0 || len(input.Tasks) > 100 {
		return fmt.Errorf("计划需包含 1–100 个任务")
	}
	if len(input.Title) > 200 {
		return fmt.Errorf("计划标题过长")
	}
	seen := make(map[string]bool, len(input.Tasks))
	for i := range input.Tasks {
		task := &input.Tasks[i]
		task.ID = strings.TrimSpace(task.ID)
		task.Title = strings.TrimSpace(task.Title)
		if task.ID == "" {
			task.ID = fmt.Sprintf("task-%d", i+1)
		}
		if len(task.ID) > 80 || task.Title == "" || len(task.Title) > 500 || seen[task.ID] {
			return fmt.Errorf("任务 ID 必须唯一，且每项都需要有效标题")
		}
		seen[task.ID] = true
		if task.Status == "" {
			task.Status = "todo"
		}
		if task.Status != "todo" && task.Status != "in_progress" && task.Status != "done" && task.Status != "blocked" {
			return fmt.Errorf("invalid status for task %s", task.ID)
		}
	}
	a.planMu.Lock()
	previousTitle, previousTasks, previousApproved, previousCanceled, previousUpdated := a.plan.Title, a.plan.Tasks, a.plan.Approved, a.plan.Canceled, a.plan.UpdatedAt
	a.plan.Title = strings.TrimSpace(input.Title)
	a.plan.Tasks = input.Tasks
	a.plan.Approved = false
	a.plan.Canceled = false
	a.plan.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := a.savePlanLocked(); err != nil {
		a.plan.Title, a.plan.Tasks, a.plan.Approved, a.plan.Canceled, a.plan.UpdatedAt = previousTitle, previousTasks, previousApproved, previousCanceled, previousUpdated
		a.planMu.Unlock()
		return err
	}
	plan := a.plan
	plan.Tasks = append([]protocol.PlanTask{}, a.plan.Tasks...)
	a.planMu.Unlock()
	a.emitPlan(plan)
	return nil
}

func (a *Actor) updateTaskFromCommand(command string) error {
	data, err := commandJSON(command, "sounder-task")
	if err != nil {
		return err
	}
	var input struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(data, &input); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	_, err = a.SetTaskStatus(strings.TrimSpace(input.ID), input.Status)
	return err
}

func (a *Actor) savePlanLocked() error {
	data, err := json.Marshal(a.plan)
	if err != nil {
		return err
	}
	return atomicPrivateWrite(a.planPath, data)
}

func (a *Actor) emitPlan(plan protocol.SessionPlan) {
	a.emit(protocol.TypePlanUpdated, map[string]any{"plan": plan})
}

func isSounderCommand(command, name string) bool {
	return command == name || strings.HasPrefix(command, name+" ") || strings.HasPrefix(command, name+"\t")
}

func commandJSON(command, name string) ([]byte, error) {
	if !isSounderCommand(command, name) {
		return nil, fmt.Errorf("expected %s --json", name)
	}
	idx := strings.Index(command, "--json")
	if idx < 0 {
		return nil, fmt.Errorf("missing --json payload")
	}
	raw := strings.TrimSpace(command[idx+len("--json"):])
	if len(raw) >= 2 && ((raw[0] == '\'' && raw[len(raw)-1] == '\'') || (raw[0] == '"' && raw[len(raw)-1] == '"')) {
		raw = raw[1 : len(raw)-1]
	}
	if !json.Valid([]byte(raw)) {
		return nil, fmt.Errorf("payload must be valid JSON")
	}
	return []byte(raw), nil
}

// SetModel changes the model used by subsequent turns without replacing session history.
func (a *Actor) SetModel(modelID, configPath string) error {
	providerID, modelName, ok := strings.Cut(strings.TrimSpace(modelID), "/")
	if !ok || providerID == "" || modelName == "" {
		return fmt.Errorf("model must be provider/model")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return fmt.Errorf("session closed")
	}
	if a.running {
		return fmt.Errorf("session busy")
	}
	if configPath != "" {
		data, err := os.ReadFile(configPath)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil {
			if err := atomicPrivateWrite(filepath.Join(a.agentDir, "models.json"), data); err != nil {
				return err
			}
			result := a.session.ModelRegistry().Refresh(context.Background(), ai.ModelsRefreshOptions{})
			if result.Aborted {
				return fmt.Errorf("model refresh cancelled")
			}
			if err := result.Errors[providerID]; err != nil {
				return err
			}
		}
	}
	model := a.session.ModelRuntime().GetModel(providerID, modelName)
	if model == nil {
		return fmt.Errorf("model not found: %s", modelID)
	}
	if err := a.session.SetModel(model); err != nil {
		return err
	}
	a.ModelID = modelID
	return nil
}

// View 返回侧栏需要的展示信息，避免控制端为每个会话再拉一次历史。
func (a *Actor) View() protocol.SessionView {
	a.mu.Lock()
	defer a.mu.Unlock()
	state := "idle"
	switch {
	case a.closed:
		state = "closed"
	case a.running:
		state = "running"
	}
	pending := ""
	pendingN := 0
	if lister, ok := a.approver.(interface {
		PendingFor(sessionID string) (int, int)
	}); ok {
		total, questions := lister.PendingFor(a.ID)
		if total > 0 {
			pendingN = total
			pending = "approval"
			if questions > 0 {
				pending = "question"
			}
			state = pending
		}
	}
	return protocol.SessionView{
		ID:           a.ID,
		Model:        a.ModelID,
		State:        state,
		Pending:      pending,
		PendingN:     pendingN,
		Title:        a.title,
		Workspace:    a.CWD,
		CreatedAt:    a.createdAt.Format(time.RFC3339),
		LastActiveAt: a.lastActive.Format(time.RFC3339),
	}
}

// RenameTitle 允许显式改名（覆盖自动生成的标题）。
func (a *Actor) RenameTitle(title string) {
	t := titleFromText(title)
	if t == "" {
		return
	}
	a.mu.Lock()
	a.title = t
	a.mu.Unlock()
}

// SetTitle 只在标题为空时生效，用于恢复历史会话时补齐标题。
func (a *Actor) SetTitle(text string) {
	title := titleFromText(text)
	if title == "" {
		return
	}
	a.mu.Lock()
	if a.title == "" {
		a.title = title
	}
	a.mu.Unlock()
}

func titleFromText(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > 40 {
			return string(r[:40]) + "…"
		}
		return line
	}
	return ""
}

func (a *Actor) Cancel() {
	a.mu.Lock()
	cancel := a.cancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *Actor) Close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	cancel := a.cancel
	a.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	close(a.done)

	a.subMu.Lock()
	for id, ch := range a.subs {
		delete(a.subs, id)
		close(ch)
	}
	a.subMu.Unlock()

	// 顺序不能反：session -> runtime -> services
	if a.session != nil {
		a.session.Close()
	}
	if a.runtime != nil {
		a.runtime.Close()
	}
	if a.services != nil {
		a.services.Close()
	}
}

func (a *Actor) quotaTimeout() time.Duration {
	if a.quota.SendTimeout > 0 {
		return a.quota.SendTimeout
	}
	return 30 * time.Minute
}

// forward 把 PiG 的 AgentEvent 归一化为稳定 Envelope。
// 不把 AgentEvent 直接透给前端：它的结构会随 PiG 版本变化。
func (a *Actor) forward(ev agent.AgentEvent) {
	switch ev.(type) {
	// PiG 的事件可能是值也可能是指针，两种都要匹配。
	case agent.MessageStartEvent, *agent.MessageStartEvent:
		a.emit(protocol.TypeMessageStart, nil)
	case agent.MessageUpdateEvent, *agent.MessageUpdateEvent:
		a.forwardThinking(ev)
		// PiG 的 Partial 是"当前完整内容"，不是增量；前端按前缀判断替换或追加。
		if payload := textPayload(ev); payload != nil {
			a.emit(protocol.TypeMessageDelta, payload)
		}
	case agent.MessageEndEvent, *agent.MessageEndEvent:
		a.emit(protocol.TypeMessageEnd, textPayload(ev))
	case agent.TurnEndEvent, *agent.TurnEndEvent:
		a.emit(protocol.TypeTurnEnd, nil)
	case agent.AgentSettledEvent, *agent.AgentSettledEvent:
		// settled 统一由 Prompt 在 Send 返回后发一次，这里丢弃，避免重复。
		return
	case agent.ToolExecutionStartEvent, *agent.ToolExecutionStartEvent:
		a.emit(protocol.TypeToolStart, map[string]any{
			"toolCallId": eventField(ev, "ToolCallID"),
			"tool":       eventField(ev, "ToolName"),
			"title":      eventField(ev, "ToolLabel"),
			"args":       eventField(ev, "Args"),
		})
	case agent.ToolExecutionUpdateEvent, *agent.ToolExecutionUpdateEvent:
		// 流式进度太密，控制端只关心 start/end。
		return
	case agent.ToolExecutionEndEvent, *agent.ToolExecutionEndEvent:
		payload := map[string]any{
			"toolCallId": eventField(ev, "ToolCallID"),
			"tool":       eventField(ev, "ToolName"),
			"isError":    eventField(ev, "IsError"),
		}
		if d := eventField(ev, "DurationMs"); d != nil {
			payload["durationMs"] = d
		}
		if r, ok := eventField(ev, "Result").(agent.AgentToolResult); ok {
			payload["output"] = toolOutput(r)
		}
		a.emit(protocol.TypeToolEnd, payload)
	case agent.AgentStartEvent, *agent.AgentStartEvent,
		agent.AgentEndEvent, *agent.AgentEndEvent,
		agent.TurnStartEvent, *agent.TurnStartEvent:
		// 内部生命周期事件，不对控制端暴露。
		return
	default:
		// 未知事件保留类型名，便于升级 PiG 后发现新增类型。
		a.emit("raw."+fmt.Sprintf("%T", ev), nil)
	}
}

// forwardThinking 把 provider 的推理流单独转发，避免和正文混在 message.delta 里。
func (a *Actor) forwardThinking(ev agent.AgentEvent) {
	var sub ai.AssistantMessageEvent
	switch e := ev.(type) {
	case agent.MessageUpdateEvent:
		sub = e.AssistantMessageEvent
	case *agent.MessageUpdateEvent:
		sub = e.AssistantMessageEvent
	}
	switch e := sub.(type) {
	case ai.ThinkingStartEvent:
		a.emit(protocol.TypeThinkingStart, nil)
	case *ai.ThinkingStartEvent:
		a.emit(protocol.TypeThinkingStart, nil)
	case ai.ThinkingDeltaEvent:
		a.emit(protocol.TypeThinkingDelta, map[string]any{"delta": e.Delta})
	case *ai.ThinkingDeltaEvent:
		a.emit(protocol.TypeThinkingDelta, map[string]any{"delta": e.Delta})
	case ai.ThinkingEndEvent:
		a.emit(protocol.TypeThinkingEnd, map[string]any{"text": e.Content})
	case *ai.ThinkingEndEvent:
		a.emit(protocol.TypeThinkingEnd, map[string]any{"text": e.Content})
	}
}

func (a *Actor) emit(t string, payload map[string]any) {
	a.mu.Lock()
	a.lastActive = time.Now()
	a.mu.Unlock()
	select {
	case <-a.done:
		return
	default:
	}

	env := protocol.Envelope{
		Seq:       a.seq.Add(1),
		SessionID: a.ID,
		Type:      t,
		TS:        time.Now().UTC(),
		Payload:   payload,
	}

	a.subMu.Lock()
	a.history = append(a.history, env)
	if len(a.history) > a.historyMax {
		a.history = a.history[len(a.history)-a.historyMax:]
	}
	for _, ch := range a.subs {
		select {
		case ch <- env:
		default:
			// 慢消费者：丢弃并计数，绝不阻塞 Agent。
			log.Printf("session %s event dropped (type=%s, seq=%d)", a.ID, t, env.Seq)
		}
	}
	a.subMu.Unlock()

	a.mu.Lock()
	sink := a.sink
	a.mu.Unlock()
	if sink != nil {
		sink(env)
	}
}

// SetEventSink 把事件同时送到隧道（云端或远程控制端）；sink 必须非阻塞。
func (a *Actor) SetEventSink(fn func(protocol.Envelope)) {
	a.mu.Lock()
	a.sink = fn
	a.mu.Unlock()
}

// NewID 生成会话 ID，供 Manager 使用。
func NewID() string { return newID() }

func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("ses_%d", time.Now().UnixNano())
	}
	return "ses_" + hex.EncodeToString(b[:])
}

// textPayload 反射提取 message 的文本块。PiG 的 AgentEvent 结构随 0.x 变化，
// 这里不绑定具体字段名：找不到就返回 nil，前端只显示"生成中"。
func textPayload(ev agent.AgentEvent) map[string]any {
	text := textOf(messageOf(ev))
	if text == "" {
		return nil
	}
	return map[string]any{"text": text}
}

func messageOf(ev any) any {
	rv := reflect.ValueOf(ev)
	for rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return nil
	}
	for _, name := range []string{"Message", "Partial", "AssistantMessage"} {
		if f := rv.FieldByName(name); f.IsValid() && f.CanInterface() {
			return f.Interface()
		}
	}
	return nil
}

// textOf 递归查找消息里的文本块：
// AgentMessage -> Assistant -> Content[] -> {Type:"text", Text}。
func textOf(v any) string {
	if v == nil {
		return ""
	}
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return ""
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return ""
	}

	if f := rv.FieldByName("Content"); f.IsValid() && (f.Kind() == reflect.Slice || f.Kind() == reflect.Array) {
		var b strings.Builder
		for i := 0; i < f.Len(); i++ {
			blk := f.Index(i)
			for blk.Kind() == reflect.Ptr || blk.Kind() == reflect.Interface {
				if blk.IsNil() {
					break
				}
				blk = blk.Elem()
			}
			if blk.Kind() != reflect.Struct {
				continue
			}
			// ai.TextContent 没有 Type 字段（类型由接口决定），直接读 Text。
			if s := blk.FieldByName("Text"); s.IsValid() && s.Kind() == reflect.String {
				b.WriteString(s.String())
			}
		}
		if b.Len() > 0 {
			return b.String()
		}
	}

	for _, name := range []string{"Assistant", "Message", "Partial"} {
		f := rv.FieldByName(name)
		if f.IsValid() && f.CanInterface() {
			if s := textOf(f.Interface()); s != "" {
				return s
			}
		}
	}
	return ""
}

// failureOf 检查 provider 失败：Send 的 err 为 nil，错误在 assistant message 里。
func failureOf(msgs []agent.AgentMessage) (string, string) {
	for i := len(msgs) - 1; i >= 0; i-- {
		a := msgs[i].Assistant
		if a == nil {
			continue
		}
		if a.StopReason == "error" || a.StopReason == "aborted" {
			return string(a.StopReason), a.ErrorMessage
		}
		break
	}
	return "", ""
}

// eventField 反射读取事件字段，避免绑定具体结构。
func eventField(ev any, name string) any {
	rv := reflect.ValueOf(ev)
	for rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return nil
	}
	f := rv.FieldByName(name)
	if !f.IsValid() || !f.CanInterface() {
		return nil
	}
	return f.Interface()
}

// toolOutput 把工具结果里的文本块拼起来，并截断到 2KB。
func toolOutput(r agent.AgentToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if t, ok := c.(ai.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	s := b.String()
	if len(s) > 2048 {
		s = s[:2048] + "…(truncated)"
	}
	return s
}

// AskQuestion 是给 Agent 用的单个问题。
type AskQuestion struct {
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
}

// askUser 通过审批通道向用户提问（支持一次多个问题），阻塞直到用户回答或超时。
func (a *Actor) askUser(ctx context.Context, questions []AskQuestion) (string, error) {
	a.mu.Lock()
	approver := a.approver
	a.mu.Unlock()
	if approver == nil {
		return "", fmt.Errorf("当前没有连接控制端，无法提问")
	}
	if len(questions) == 0 {
		return "", fmt.Errorf("没有问题内容")
	}

	args := map[string]any{"questions": questions}
	reason := questions[0].Question
	if len(questions) == 1 && len(questions[0].Options) > 0 {
		args["options"] = questions[0].Options
	}
	if len(questions) > 1 {
		reason = fmt.Sprintf("%d 个问题需要确认", len(questions))
	}
	req := approval.Request{
		ID:        newID(),
		SessionID: a.ID,
		Tool:      "ask_user",
		Level:     "question",
		Reason:    reason,
		Args:      args,
	}
	a.emit(protocol.TypeApprovalAsk, map[string]any{
		"approvalId": req.ID,
		"tool":       req.Tool,
		"level":      req.Level,
		"reason":     req.Reason,
		"args":       req.Args,
	})
	res, err := approver.Ask(ctx, req)
	if err != nil {
		return "", err
	}
	if !res.Allow {
		return "", fmt.Errorf("用户取消了回答")
	}
	raw := strings.TrimSpace(res.Reason)
	if raw == "" {
		return "", fmt.Errorf("用户没有给出内容")
	}
	return formatAskAnswers(questions, raw), nil
}

// formatAskAnswers 把用户回答整理成模型容易读的文本。
func formatAskAnswers(questions []AskQuestion, raw string) string {
	var payload struct {
		Answers []struct {
			Question string `json:"question"`
			Answer   string `json:"answer"`
		} `json:"answers"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err == nil && len(payload.Answers) > 0 {
		var b strings.Builder
		b.WriteString("用户回答：\n")
		for i, a := range payload.Answers {
			q := a.Question
			if q == "" && i < len(questions) {
				q = questions[i].Question
			}
			fmt.Fprintf(&b, "%d) %s → %s\n", i+1, q, a.Answer)
		}
		return strings.TrimSpace(b.String())
	}
	return "用户回答：" + raw
}

// parseAskUser 识别 `sounder-ask ...` 这种约定写法。
//   - 单个问题：sounder-ask "问题" [--options "A|B"]
//   - 多个问题：sounder-ask --json '{"questions":[{"question":"..","options":["A","B"]}]}'
func parseAskUser(args json.RawMessage) ([]AskQuestion, bool) {
	var p struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, false
	}
	cmd := strings.TrimSpace(p.Command)
	if !strings.HasPrefix(cmd, "sounder-ask") {
		return nil, false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(cmd, "sounder-ask"))

	// 多问题：--json '{...}'
	if idx := strings.Index(rest, "--json"); idx >= 0 {
		raw := strings.TrimSpace(rest[idx+len("--json"):])
		raw = strings.Trim(raw, "\"'")
		var payload struct {
			Questions []AskQuestion `json:"questions"`
		}
		if err := json.Unmarshal([]byte(raw), &payload); err == nil && len(payload.Questions) > 0 {
			out := payload.Questions[:0]
			for _, q := range payload.Questions {
				if strings.TrimSpace(q.Question) != "" {
					out = append(out, q)
				}
			}
			if len(out) > 0 {
				return out, true
			}
		}
		return nil, false
	}

	var options []string
	if idx := strings.Index(rest, "--options"); idx >= 0 {
		raw := strings.TrimSpace(rest[idx+len("--options"):])
		raw = strings.Trim(raw, "\"'")
		for _, part := range strings.Split(raw, "|") {
			if opt := strings.TrimSpace(strings.Trim(part, "\"'")); opt != "" {
				options = append(options, opt)
			}
		}
		rest = strings.TrimSpace(rest[:idx])
	}
	question := strings.Trim(rest, "\"'`")
	if question == "" {
		return nil, false
	}
	return []AskQuestion{{Question: question, Options: options}}, true
}
