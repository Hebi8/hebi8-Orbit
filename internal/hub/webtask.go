package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

var webThreadID = regexp.MustCompile("^[A-Za-z0-9_-]{1,160}$")
var webTaskID = regexp.MustCompile("^[0-9a-f]{32}$")

// The binding is an opaque account/thread/first-turn proof, never a URL,
// login session or a credential. It is not exposed to browser clients.
type webObservation struct {
	Thread   string                  `json:"thread"`
	Preview  protocol.WebTaskPreview `json:"preview"`
	Binding  string                  `json:"binding"`
	Phase    string                  `json:"phase"`
	Card     *protocol.WebTaskCard   `json:"card"`
	Events   []protocol.WebTaskEvent `json:"events"`
	Answer   string                  `json:"answer"`
	AnswerID string                  `json:"answerId"`
	Verdict  string                  `json:"verdict"`
	Reason   string                  `json:"reason"`
	Archive  string                  `json:"archive"`
	Problem  string                  `json:"problem"`
	Fixture  bool                    `json:"fixture"`
}

func (s *Server) webRPC(ctx context.Context, machine, op string, args map[string]any) (webObservation, error) {
	var obs webObservation
	if !s.runners.HasCapability(machine, protocol.RunnerCapWebTask) {
		return obs, errors.New("目标设备没有在线的 Web 任务执行器")
	}
	args["op"] = op
	res, err := s.runners.CallRPC(ctx, machine, protocol.RunnerCapWebTask, args, 32*time.Second)
	if err != nil || !res.OK {
		return obs, errors.New("无法确认设备回执，请检查本机 Web 任务进程")
	}
	b, err := json.Marshal(res.Data)
	if err != nil || json.Unmarshal(b, &obs) != nil {
		return obs, errors.New("设备回执格式有误")
	}
	if obs.Problem != "" {
		return obs, errors.New(obs.Problem)
	}
	return obs, nil
}

func (s *Server) webTaskList(w http.ResponseWriter, r *http.Request) {
	if actorKindFromContext(r.Context()) != protocol.ActorHuman {
		writeAPIError(w, 403, "ERR_HUMAN_REQUIRED", "需要本人操作")
		return
	}
	list, err := s.store.WebTasks(r.Context(), false)
	if err != nil {
		writeAPIError(w, 500, "ERR_WEB_LIST", "不能读取 Web 任务")
		return
	}
	out := protocol.WebTaskList{Machines: []string{}, Tasks: []protocol.WebTask{}}
	s.mu.RLock()
	for mid := range s.machines.Machines {
		if s.runners.HasCapability(mid, protocol.RunnerCapWebTask) {
			out.Machines = append(out.Machines, mid)
		}
	}
	s.mu.RUnlock()
	slices.Sort(out.Machines)
	for _, t := range list {
		out.Tasks = append(out.Tasks, t.WebTask)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, out)
}

func (s *Server) webTaskRequest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if actorKindFromContext(ctx) != protocol.ActorHuman {
		writeAPIError(w, 403, "ERR_HUMAN_REQUIRED", "需要本人操作")
		return
	}
	var q protocol.WebTaskRequest
	fail := func(msg string) { writeAPIError(w, 409, "ERR_WEB_ACTION", msg) }
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 96<<10))
	d.DisallowUnknownFields()
	if d.Decode(&q) != nil || d.Decode(new(any)) != io.EOF {
		writeAPIError(w, 400, "ERR_WEB_INPUT", "参数格式有误")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if q.Op == "preview" {
		out, err := s.webRPC(ctx, q.MachineID, "preview", map[string]any{"inject": q.Inject})
		if err != nil {
			fail(err.Error())
			return
		}
		if !webTaskID.MatchString(out.Preview.Ticket) || q.Inject && out.Preview.Characters < 1 {
			fail("未取得可发送的开场")
			return
		}
		out.Preview.MachineID = q.MachineID
		writeJSON(w, 200, out.Preview)
		return
	}
	if !webTaskID.MatchString(q.ID) {
		fail("无效的任务编号")
		return
	}
	if q.Op == "start" || q.Op == "mode" {
		if q.Policy != "manual" && q.Policy != "review" && !(q.Policy == "all" && q.ConfirmAll) {
			fail("请明确确认本任务的授权范围")
			return
		}
	}
	unlock := s.webLocks.Lock(q.ID)
	defer unlock()
	task, err := s.store.WebTask(ctx, q.ID)
	if q.Op == "start" {
		if err == nil {
			if task.Prompt != q.Prompt || task.Origin != q.MachineID || task.Inject != q.Inject {
				fail("预览已被其他任务使用")
				return
			}
			writeJSON(w, 200, task.WebTask)
			return
		}
		if !errors.Is(err, store.ErrNotFound) || strings.TrimSpace(q.Prompt) == "" || len(q.Prompt) > 32768 || !s.runners.HasCapability(q.MachineID, protocol.RunnerCapWebTask) {
			fail("请检查任务内容和执行设备")
			return
		}
		task.WebTask = protocol.WebTask{ID: q.ID, Prompt: q.Prompt, MachineID: q.MachineID, Origin: q.MachineID, Inject: q.Inject, Policy: q.Policy, CreatedAt: time.Now().UnixMilli(), Phase: "starting", Archive: "off", Events: []protocol.WebTaskEvent{}}
		if err = s.store.SaveWebTask(ctx, &task); err != nil {
			fail("无法登记任务")
			return
		}
		writeJSON(w, 202, task.WebTask)
		return
	}
	if err != nil || task.Version != q.Version {
		fail("任务状态已变化，请刷新后重试")
		return
	}
	if !task.Live() && q.Op != "resume" {
		fail("任务已停止观察或已结束")
		return
	}
	switch q.Op {
	case "mode":
		task.Policy = q.Policy
		task.Reviewed = ""
		webEvent(&task, "step", "审批模式已变更为 "+q.Policy)
	case "pause":
		if !task.Bound {
			fail("请等待本次提交的回执")
			return
		}
		task.Phase = "paused"
		task.Policy = "manual"
		task.Card = nil
		webEvent(&task, "step", "已暂停观察及自动审批，平台任务可能仍在运行")
	case "resume":
		if task.Phase != "paused" && task.Phase != "uncertain" {
			fail("当前状态不可恢复")
			return
		}
		task.Phase = "running"
		task.Policy = "manual"
		task.Issue = ""
		webEvent(&task, "step", "恢复只读观察，不重新提交")
	case "move":
		if !task.Bound || q.MachineID == task.MachineID || task.InFlight != "" {
			fail("需先确认会话归属并等待当前操作完成")
			return
		}
		obs, err := s.webRPC(ctx, q.MachineID, "attach", map[string]any{"id": task.ID, "binding": task.Binding, "fixture": task.Fixture})
		if err != nil {
			fail(err.Error())
			return
		}
		if obs.Binding != task.Binding || obs.Fixture != task.Fixture {
			fail("目标设备的会话不同")
			return
		}
		old := task.MachineID
		task.MachineID = q.MachineID
		task.Policy = "manual"
		task.Reviewed = ""
		task.Card = nil
		task.Phase = "running"
		task.Issue = ""
		webEvent(&task, "step", fmt.Sprintf("观察与审批从 %s 转到 %s，已恢复手动确认", old, task.MachineID))
	case "allow", "deny":
		if task.Phase != "waiting" || task.Card == nil || !task.Card.Actionable || q.CardID != task.Card.ID || task.InFlight != "" || task.Issue != "" {
			fail("确认卡已失效或需在原应用处理")
			return
		}
		// A mobile client may disappear immediately after tapping Allow.
		// Once accepted, persist the result independently of that HTTP connection.
		decisionCtx, cancel := context.WithTimeout(s.lifeCtx, 35*time.Second)
		defer cancel()
		if err = s.webDecide(decisionCtx, &task, q.Op, "human"); err != nil {
			fail(err.Error())
			return
		}
		writeJSON(w, 200, task.WebTask)
		return
	default:
		fail("未知操作")
		return
	}
	if err = s.store.SaveWebTask(ctx, &task); err != nil {
		fail("操作未保存，请刷新状态")
		return
	}
	writeJSON(w, 200, task.WebTask)
}

func webEvent(t *store.WebTaskRecord, kind, text string) {
	t.Events = append(t.Events, protocol.WebTaskEvent{ID: fmt.Sprintf("hub-%d", len(t.Events)), Kind: kind, Text: text, At: time.Now().UnixMilli()})
	if t.Archive == "sent" {
		t.Archive = "pending"
	}
}

func webObserve(t *store.WebTaskRecord, obs webObservation) error {
	if obs.Binding == "" || (t.Bound && (obs.Binding != t.Binding || obs.Fixture != t.Fixture)) {
		return errors.New("账号或会话绑定不匹配")
	}
	if obs.Phase != "running" && obs.Phase != "waiting" && obs.Phase != "completed" && obs.Phase != "failed" {
		return errors.New("未知的页面状态")
	}
	if (obs.Phase == "waiting") != (obs.Card != nil) || (obs.Card != nil && (obs.Card.ID == "" || obs.Card.Text == "")) {
		return errors.New("确认卡不完整")
	}
	if obs.Phase == "completed" && (obs.AnswerID == "" || strings.TrimSpace(obs.Answer) == "") {
		return errors.New("没有可归属的最终回复")
	}
	if !t.Bound {
		if !obs.Fixture && webThreadID.MatchString(obs.Thread) {
			t.Thread = obs.Thread
		}
		t.Binding = obs.Binding
		t.Bound = true
		t.Fixture = obs.Fixture
		if obs.Archive == "pending" {
			t.Archive = "pending"
		}
		webEvent(t, "step", "已核实账号、会话和首条提交")
	}
	if t.InFlight != "" && t.InFlight != "start" {
		webEvent(t, "gap", "上一次操作未收到确定回执，已切回手动确认")
		t.Policy = "manual"
	}
	t.InFlight = ""
	t.Issue = ""
	if t.Card != nil && (obs.Card == nil || obs.Card.ID != t.Card.ID) {
		webEvent(t, "gap", "原确认卡已离开视图，未推断为允许或拒绝")
	}
	seen := make(map[string]bool, len(t.Events))
	for _, e := range t.Events {
		seen[e.ID] = true
	}
	for _, e := range obs.Events {
		if e.ID == "" || seen[e.ID] || strings.HasPrefix(e.ID, "hub-") || e.At <= 0 || strings.TrimSpace(e.Text) == "" {
			continue
		}
		switch e.Kind {
		case "step", "tool", "result", "artifact", "retry", "error", "gap":
		default:
			continue
		}
		e.Actor = ""
		t.Events = append(t.Events, e)
		seen[e.ID] = true
		if t.Archive == "sent" {
			t.Archive = "pending"
		}
	}
	if obs.Card != nil && slices.Contains(t.Attempted, obs.Card.ID) {
		obs.Card.Auto = false
		obs.Card.Actionable = false
	}
	if obs.Card != nil && t.LastCard != obs.Card.ID {
		t.LastCard = obs.Card.ID
		webEvent(t, "permission", obs.Card.Text)
	}
	t.Phase, t.Card = obs.Phase, obs.Card
	if t.Phase == "completed" {
		t.Answer, t.AnswerID = obs.Answer, obs.AnswerID
		webEvent(t, "receipt", "已读取完整回复")
	}
	if t.Phase == "failed" {
		webEvent(t, "error", "平台报告任务失败")
	}
	return nil
}

// A human decision and a policy decision share the same last-moment card
// validation. No synthetic human identity is ever sent to /approvals.
func (s *Server) webDecide(ctx context.Context, t *store.WebTaskRecord, action, actor string) error {
	card := t.Card.ID
	t.InFlight = card
	t.Attempted = append(t.Attempted, card)
	t.Reviewed = card
	if err := s.store.SaveWebTask(ctx, t); err != nil {
		return err
	}
	obs, err := s.webRPC(ctx, t.MachineID, action, map[string]any{"id": t.ID, "binding": t.Binding, "cardId": card, "fixture": t.Fixture, "actor": actor})
	if err != nil || obs.Binding != t.Binding || obs.Verdict != action {
		t.Policy = "manual"
		t.Issue = "未确认执行结果，等待重新观察，不会自动重试"
		if err != nil {
			t.Issue = err.Error()
		}
		webEvent(t, "gap", t.Issue)
	} else {
		kind, text := "approved", "允许一次"
		if action == "deny" {
			kind, text = "denied", "拒绝"
		}
		label := map[string]string{"human": "本人", "review": "自动审查", "all": "本任务全同意"}[actor]
		webEvent(t, kind, label+" · "+text)
		t.Events[len(t.Events)-1].Actor = actor
		t.Issue = ""
	}
	t.InFlight = ""
	t.Card = nil
	t.Phase = "running"
	return s.store.SaveWebTask(ctx, t)
}

func (s *Server) webAdvance(ctx context.Context, t *store.WebTaskRecord) error {
	if t.Live() {
		op := "observe"
		args := map[string]any{"id": t.ID, "binding": t.Binding, "fixture": t.Fixture}
		if t.Phase == "starting" && t.InFlight == "" {
			op = "start"
			args["prompt"] = t.Prompt
			args["inject"] = t.Inject
			t.InFlight = "start"
			if err := s.store.SaveWebTask(ctx, t); err != nil {
				return err
			}
		}
		obs, err := s.webRPC(ctx, t.MachineID, op, args)
		if err == nil {
			err = webObserve(t, obs)
		}
		if err != nil {
			t.Issue = err.Error()
			// The worker can recover the receipt of a lost start by ID, but no
			// subsequent poll is allowed to submit the prompt again.
			if !t.Bound {
				t.Phase = "uncertain"
				t.Policy = "manual"
			}
		} else if c := t.Card; c != nil && c.Actionable && c.Auto && t.Policy != "manual" && t.Reviewed != c.ID {
			t.Reviewed = c.ID
			action := "allow"
			if t.Policy == "review" {
				result, err := s.webRPC(ctx, t.MachineID, "review", map[string]any{"id": t.ID, "binding": t.Binding, "fixture": t.Fixture, "cardId": c.ID, "prompt": t.Prompt, "events": t.Events})
				action = "manual"
				if err == nil && result.Binding == t.Binding && (result.Verdict == "allow" || result.Verdict == "deny") {
					action = result.Verdict
				}
				webEvent(t, "step", "自动审查 · "+action+" "+result.Reason)
			}
			if action != "manual" {
				return s.webDecide(ctx, t, action, t.Policy)
			}
		}
	}
	if t.Archive == "pending" && t.Bound {
		result, err := s.webRPC(ctx, t.Origin, "archive", map[string]any{"id": t.ID, "binding": t.Binding, "fixture": t.Fixture, "events": t.Events, "answer": t.Answer, "answerId": t.AnswerID})
		if err == nil && (result.Archive == "sent" || result.Archive == "forgotten" || result.Archive == "skipped") {
			t.Archive = result.Archive
			t.ArchiveIssue = ""
		} else {
			t.ArchiveIssue = "来源设备暂未确认，保留队列并重试"
		}
	}
	return nil
}

func (s *Server) webPass(ctx context.Context, wg *sync.WaitGroup) {
	tasks, err := s.store.WebTasks(ctx, true)
	if err != nil {
		return
	}
	for _, row := range tasks {
		unlock, ok := s.webLocks.TryLock(row.ID)
		if !ok {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer unlock()
			if !s.enterWrite() {
				return
			}
			defer s.writeGate.RUnlock()
			t, err := s.store.WebTask(ctx, row.ID)
			if err != nil || t.Version != row.Version {
				return
			}
			if err = s.webAdvance(ctx, &t); err == nil && !reflect.DeepEqual(row, t) {
				err = s.store.SaveWebTask(ctx, &t)
			}
			if err != nil && ctx.Err() == nil {
				log.Printf("web task %s: %v", row.ID, err)
			}
		}()
	}
}

func (s *Server) startWebTasks(ctx context.Context, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(1500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.webPass(ctx, wg)
			}
		}
	}()
}
