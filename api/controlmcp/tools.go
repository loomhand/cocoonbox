package controlmcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/projecteru2/core/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/loomhand/cocoonbox/api/boxes"
	controlv1 "github.com/loomhand/cocoonbox/api/gen/cocoonbox/control/v1"
	"github.com/loomhand/cocoonbox/api/mcpwire"
	"github.com/loomhand/cocoonbox/api/oauth"
)

const (
	stateAbsent       = "absent"
	textType          = "text"
	boxProperty       = `{"type":"string","description":"The box's name or id; without it, your first box."}`
	usagePeriodSchema = `{"type":"object","properties":{"since_ms":{"type":"integer"},"requests":{"type":"integer"},"prompt_tokens":{"type":"integer"},"completion_tokens":{"type":"integer"},"total_tokens":{"type":"integer"},"cost_micros":{"type":"integer"},"models":{"type":"array","items":{"type":"object","properties":{"model":{"type":"string"},"requests":{"type":"integer"},"prompt_tokens":{"type":"integer"},"completion_tokens":{"type":"integer"},"total_tokens":{"type":"integer"},"cost_micros":{"type":"integer"}},"required":["model","requests","prompt_tokens","completion_tokens","total_tokens","cost_micros"]}}},"required":["since_ms","requests","prompt_tokens","completion_tokens","total_tokens","cost_micros","models"]}`

	errUpgradeUnconfirmed toolError = "Upgrading restarts running programs; the files of the default user, `user`, under /home/user and /workspace (caches and the trash aside), logins and agent history are kept, and a desktop box reinstalls its apt packages from Ubuntu; other software installed outside those folders is not kept. Call again with confirm: true."
	errUpgradeCurrent     toolError = "Already on the latest image."
	errAsleep             toolError = "The box is hibernated. Call box_ensure to wake it first."
	errAbsent             toolError = "The box is absent. Call box_ensure to bring it up first."
	errDeleteUnconfirmed  toolError = "Deleting removes the box and stops its running programs; its last saved state is kept for 7 days, then removed. Call again with confirm: true."
	errDeleteUnnamed      toolError = "Name the box to delete in box."
	errNoGrantBox         toolError = "This client has created no box yet; box_create creates one."
	errDeleteChosen       toolError = "This client may delete only the boxes it created."
)

var toolSpecs = []toolSpec{
	{
		Name:         "box_list",
		Title:        "List boxes",
		Description:  "List your cocoonbox boxes with their names, states and images.",
		InputSchema:  jsontext.Value(`{"type":"object","properties":{},"additionalProperties":false}`),
		OutputSchema: jsontext.Value(`{"type":"object","properties":{"boxes":{"type":"array","items":{"type":"object","properties":{"box_id":{"type":"string"},"name":{"type":"string"},"state":{"type":"string"},"image":{"type":"string"},"last_saved_at_ms":{"type":"integer"}},"required":["box_id","name","state","image","last_saved_at_ms"]}}},"required":["boxes"]}`),
		Annotations:  jsontext.Value(`{"title":"List boxes","readOnlyHint":true}`),
	},
	{
		Name:         "box_status",
		Title:        "Show box status",
		Description:  "Show the state of your cocoonbox box: running or hibernated, its image, whether an upgrade is available, when your files were last saved, and when it last restarted from its disk, losing what was only in memory.",
		InputSchema:  jsontext.Value(`{"type":"object","properties":{"box":` + boxProperty + `},"additionalProperties":false}`),
		OutputSchema: jsontext.Value(`{"type":"object","properties":{"box_id":{"type":"string"},"name":{"type":"string"},"state":{"type":"string"},"image":{"type":"string"},"latest_image":{"type":"string"},"upgrade_available":{"type":"boolean"},"last_saved_at_ms":{"type":"integer"},"restarted_at_ms":{"type":"integer"}},"required":["box_id","name","state","image","latest_image","upgrade_available","last_saved_at_ms"]}`),
		Annotations:  jsontext.Value(`{"title":"Show box status","readOnlyHint":true}`),
	},
	{
		Name:         "box_ensure",
		Title:        "Start or wake box",
		Description:  "Start or wake your cocoonbox box and wait until it is running. Waking takes a few seconds; creating a new box takes longer.",
		InputSchema:  jsontext.Value(`{"type":"object","properties":{"box":` + boxProperty + `,"wait":{"type":"boolean","default":true}},"additionalProperties":false}`),
		OutputSchema: jsontext.Value(`{"type":"object","properties":{"box_id":{"type":"string"},"state":{"type":"string"},"operation_id":{"type":"string"},"note":{"type":"string"}},"required":["box_id","state","operation_id"]}`),
		Annotations:  jsontext.Value(`{"title":"Start or wake box","destructiveHint":false}`),
	},
	{
		Name:         "box_create",
		Title:        "Create box",
		Description:  "Create another cocoonbox box with this name and wait until it is running. Your other boxes stay as they are; only a limited number may run at once.",
		InputSchema:  jsontext.Value(`{"type":"object","properties":{"name":{"type":"string"},"image":{"type":"string","description":"An image family, such as cbdroid for an Android phone, or an image; without it, your usual desktop."},"wait":{"type":"boolean","default":true}},"required":["name"],"additionalProperties":false}`),
		OutputSchema: jsontext.Value(`{"type":"object","properties":{"box_id":{"type":"string"},"name":{"type":"string"},"state":{"type":"string"},"operation_id":{"type":"string"}},"required":["box_id","name","state","operation_id"]}`),
		Annotations:  jsontext.Value(`{"title":"Create box","destructiveHint":false}`),
	},
	{
		Name:         "box_hibernate",
		Title:        "Hibernate box",
		Description:  "Hibernate your cocoonbox box. Running programs and memory are kept and come back on the next wake.",
		InputSchema:  jsontext.Value(`{"type":"object","properties":{"box":` + boxProperty + `},"additionalProperties":false}`),
		OutputSchema: jsontext.Value(`{"type":"object","properties":{"box_id":{"type":"string"},"state":{"type":"string"},"operation_id":{"type":"string"}},"required":["box_id","state","operation_id"]}`),
		Annotations:  jsontext.Value(`{"title":"Hibernate box","destructiveHint":false}`),
	},
	{
		Name:         "box_save",
		Title:        "Save box",
		Description:  "Save your files, logins and agent history from the box to storage now. On a desktop box the browser closes during the save.",
		InputSchema:  jsontext.Value(`{"type":"object","properties":{"box":` + boxProperty + `},"additionalProperties":false}`),
		OutputSchema: jsontext.Value(`{"type":"object","properties":{"box_id":{"type":"string"},"last_saved_at_ms":{"type":"integer"},"operation_id":{"type":"string"},"bytes":{"type":"integer"}},"required":["box_id","last_saved_at_ms","operation_id","bytes"]}`),
		Annotations:  jsontext.Value(`{"title":"Save box","destructiveHint":true}`),
	},
	{
		Name:         "box_upgrade",
		Title:        "Upgrade box",
		Description:  "Move your box to the latest image of its kind. Running programs restart; the files of the default user, `user`, under /home/user and /workspace (caches and the trash aside), logins and agent history are kept, and a desktop box reinstalls its apt packages from Ubuntu after it starts; other software installed outside those folders (other apt sources, .deb files, /opt, /usr/local) is not kept. Requires confirm: true.",
		InputSchema:  jsontext.Value(`{"type":"object","properties":{"box":` + boxProperty + `,"confirm":{"type":"boolean"}},"required":["confirm"],"additionalProperties":false}`),
		OutputSchema: jsontext.Value(`{"type":"object","properties":{"box_id":{"type":"string"},"state":{"type":"string"},"image":{"type":"string"},"operation_id":{"type":"string"}},"required":["box_id","state","image","operation_id"]}`),
		Annotations:  jsontext.Value(`{"title":"Upgrade box","destructiveHint":true}`),
	},
	{
		Name:         "box_delete",
		Title:        "Delete box",
		Description:  "Delete one of your cocoonbox boxes. A running box is saved first; its saved state is kept for 7 days, then removed. Requires the box and confirm: true.",
		InputSchema:  jsontext.Value(`{"type":"object","properties":{"box":` + boxProperty + `,"confirm":{"type":"boolean"}},"required":["box","confirm"],"additionalProperties":false}`),
		OutputSchema: jsontext.Value(`{"type":"object","properties":{"box_id":{"type":"string"},"operation_id":{"type":"string"}},"required":["box_id","operation_id"]}`),
		Annotations:  jsontext.Value(`{"title":"Delete box","destructiveHint":true}`),
	},
	{
		Name:         "usage",
		Title:        "Show model usage",
		Description:  "Show the model usage gw metered for your account, all your boxes together: requests, tokens and cost in micro-dollars today and this month (UTC), by model, with your daily cost cap (-1 unlimited) and what is left of it today. Your own model client's tokens are not in it.",
		InputSchema:  jsontext.Value(`{"type":"object","properties":{},"additionalProperties":false}`),
		OutputSchema: jsontext.Value(`{"type":"object","properties":{"today":` + usagePeriodSchema + `,"month":` + usagePeriodSchema + `,"daily_cap_micros":{"type":"integer"},"default_cap":{"type":"boolean"},"remaining_today_micros":{"type":"integer"}},"required":["today","month","daily_cap_micros","default_cap","remaining_today_micros"]}`),
		Annotations:  jsontext.Value(`{"title":"Show model usage","readOnlyHint":true}`),
	},
}

type (
	progressFunc func(message string)
	toolFunc     func() (any, error)
)

// toolError is a refusal the model reads as an isError result.
type toolError string

func (e toolError) Error() string { return string(e) }

type toolSpec struct {
	Name         string         `json:"name"`
	Title        string         `json:"title"`
	Description  string         `json:"description"`
	InputSchema  jsontext.Value `json:"inputSchema"`
	OutputSchema jsontext.Value `json:"outputSchema"`
	Annotations  jsontext.Value `json:"annotations"`
}

type toolResult struct {
	Content           []textContent `json:"content"`
	StructuredContent any           `json:"structuredContent,omitzero"`
	IsError           bool          `json:"isError"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type statusResult struct {
	BoxID            string `json:"box_id"`
	Name             string `json:"name"`
	State            string `json:"state"`
	Image            string `json:"image"`
	LatestImage      string `json:"latest_image"`
	UpgradeAvailable bool   `json:"upgrade_available"`
	LastSavedAtMs    int64  `json:"last_saved_at_ms"`
	RestartedAtMs    int64  `json:"restarted_at_ms,omitzero"`
}

type boxArgs struct {
	Box string `json:"box"`
}

type confirmArgs struct {
	Box     string `json:"box"`
	Confirm bool   `json:"confirm"`
}

type listResult struct {
	Boxes []listEntry `json:"boxes"`
}

type listEntry struct {
	BoxID         string `json:"box_id"`
	Name          string `json:"name"`
	State         string `json:"state"`
	Image         string `json:"image"`
	LastSavedAtMs int64  `json:"last_saved_at_ms"`
}

type createResult struct {
	BoxID       string `json:"box_id"`
	Name        string `json:"name"`
	State       string `json:"state"`
	OperationID string `json:"operation_id"`
}

type deleteResult struct {
	BoxID       string `json:"box_id"`
	OperationID string `json:"operation_id"`
}

type operationResult struct {
	BoxID       string `json:"box_id"`
	State       string `json:"state"`
	OperationID string `json:"operation_id"`
	Note        string `json:"note,omitzero"`
}

type saveResult struct {
	BoxID         string `json:"box_id"`
	LastSavedAtMs int64  `json:"last_saved_at_ms"`
	OperationID   string `json:"operation_id"`
	Bytes         uint64 `json:"bytes"`
}

type usageResult struct {
	Today                usagePeriod `json:"today"`
	Month                usagePeriod `json:"month"`
	DailyCapMicros       int64       `json:"daily_cap_micros"`
	DefaultCap           bool        `json:"default_cap"`
	RemainingTodayMicros int64       `json:"remaining_today_micros"`
}

type usagePeriod struct {
	SinceMs          int64        `json:"since_ms"`
	Requests         int64        `json:"requests"`
	PromptTokens     int64        `json:"prompt_tokens"`
	CompletionTokens int64        `json:"completion_tokens"`
	TotalTokens      int64        `json:"total_tokens"`
	CostMicros       int64        `json:"cost_micros"`
	Models           []modelUsage `json:"models"`
}

type modelUsage struct {
	Model            string `json:"model"`
	Requests         int64  `json:"requests"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	TotalTokens      int64  `json:"total_tokens"`
	CostMicros       int64  `json:"cost_micros"`
}

type upgradeResult struct {
	BoxID       string `json:"box_id"`
	State       string `json:"state"`
	Image       string `json:"image"`
	OperationID string `json:"operation_id"`
}

// call runs one tool as the user in ctx; progress receives each event of the operation it waits on.
func (s *Server) call(ctx context.Context, call *callParams, progress progressFunc) (*toolResult, *mcpwire.Error) {
	switch call.Name {
	case "box_list":
		return withArguments(call.Arguments, &struct{}{}, func() (any, error) { return s.list(ctx) })
	case "box_status":
		var args boxArgs
		return withArguments(call.Arguments, &args, func() (any, error) { return s.status(ctx, args.Box) })
	case "box_ensure":
		var args struct {
			Box  string `json:"box"`
			Wait *bool  `json:"wait"`
		}
		return withArguments(call.Arguments, &args, func() (any, error) {
			return s.ensure(ctx, args.Box, args.Wait == nil || *args.Wait, progress)
		})
	case "box_create":
		var args struct {
			Name  string `json:"name"`
			Image string `json:"image"`
			Wait  *bool  `json:"wait"`
		}
		return withArguments(call.Arguments, &args, func() (any, error) {
			return s.create(ctx, &controlv1.CreateBoxRequest{Name: args.Name, Image: args.Image}, args.Wait == nil || *args.Wait, progress)
		})
	case "box_hibernate":
		var args boxArgs
		return withArguments(call.Arguments, &args, func() (any, error) { return s.hibernate(ctx, args.Box, progress) })
	case "box_save":
		var args boxArgs
		return withArguments(call.Arguments, &args, func() (any, error) { return s.save(ctx, args.Box, progress) })
	case "box_upgrade":
		var args confirmArgs
		return withArguments(call.Arguments, &args, func() (any, error) {
			if !args.Confirm {
				return nil, errUpgradeUnconfirmed
			}
			return s.upgrade(ctx, args.Box, progress)
		})
	case "box_delete":
		var args confirmArgs
		return withArguments(call.Arguments, &args, func() (any, error) {
			if !args.Confirm {
				return nil, errDeleteUnconfirmed
			}
			return s.delete(ctx, args.Box, progress)
		})
	case "usage":
		return withArguments(call.Arguments, &struct{}{}, func() (any, error) { return s.usage(ctx) })
	default:
		return nil, &mcpwire.Error{Code: mcpwire.CodeInvalidParams, Message: "unknown tool: " + call.Name}
	}
}

func (s *Server) list(ctx context.Context) (*listResult, error) {
	list, err := s.visible(ctx)
	if err != nil {
		return nil, err
	}
	out := &listResult{}
	for _, b := range list {
		out.Boxes = append(out.Boxes, listEntry{BoxID: b.GetId(), Name: b.GetName(), State: stateName(b.GetState()), Image: b.GetImage(), LastSavedAtMs: b.GetLastSavedAtMs()})
	}
	return out, nil
}

func (s *Server) status(ctx context.Context, ref string) (*statusResult, error) {
	box, err := s.box(ctx, ref)
	if err != nil || box == nil {
		return &statusResult{State: stateAbsent}, err
	}
	return &statusResult{
		BoxID:            box.GetId(),
		Name:             box.GetName(),
		State:            stateName(box.GetState()),
		Image:            box.GetImage(),
		LatestImage:      box.GetLatestImage(),
		UpgradeAvailable: box.GetImage() != "" && box.GetLatestImage() != "" && box.GetImage() != box.GetLatestImage(),
		LastSavedAtMs:    box.GetLastSavedAtMs(),
		RestartedAtMs:    box.GetRestartedAtMs(),
	}, nil
}

func (s *Server) ensure(ctx context.Context, ref string, wait bool, progress progressFunc) (*operationResult, error) {
	resp, err := s.startEnsure(ctx, ref)
	if err != nil {
		return nil, err
	}
	res := &operationResult{BoxID: resp.GetBox().GetId(), State: stateName(resp.GetBox().GetState()), OperationID: resp.GetOperation().GetId()}
	if res.OperationID == "" || !wait {
		return res, nil
	}
	if _, err = s.finish(ctx, "Ensure", res.OperationID, progress); err != nil {
		return nil, err
	}
	box, err := s.box(ctx, res.BoxID)
	res.State = stateName(box.GetState())
	if box.GetRestartedAtMs() > resp.GetBox().GetRestartedAtMs() {
		res.Note = restartedNote(box.GetRestartedAtMs())
	}
	return res, err
}

func (s *Server) create(ctx context.Context, req *controlv1.CreateBoxRequest, wait bool, progress progressFunc) (*createResult, error) {
	resp, err := s.startCreate(ctx, req)
	if err != nil {
		return nil, err
	}
	res := &createResult{BoxID: resp.GetBox().GetId(), Name: resp.GetBox().GetName(), State: stateName(resp.GetBox().GetState()), OperationID: resp.GetOperation().GetId()}
	if res.OperationID == "" || !wait {
		return res, nil
	}
	if _, err = s.finish(ctx, "Create", res.OperationID, progress); err != nil {
		return nil, err
	}
	box, err := s.box(ctx, res.BoxID)
	res.State = stateName(box.GetState())
	return res, err
}

func (s *Server) hibernate(ctx context.Context, ref string, progress progressFunc) (*operationResult, error) {
	box, err := s.runningBox(ctx, ref, controlv1.BoxState_BOX_STATE_FAILED)
	if err != nil {
		return nil, err
	}
	op, err := s.boxes.Hibernate(ctx, &controlv1.BoxRef{BoxId: box.GetId()})
	if err != nil {
		return nil, err
	}
	if _, err = s.finish(ctx, "Hibernate", op.GetId(), progress); err != nil {
		return nil, err
	}
	box, err = s.box(ctx, op.GetBoxId())
	return &operationResult{BoxID: op.GetBoxId(), State: stateName(box.GetState()), OperationID: op.GetId()}, err
}

func (s *Server) save(ctx context.Context, ref string, progress progressFunc) (*saveResult, error) {
	box, err := s.runningBox(ctx, ref)
	if err != nil {
		return nil, err
	}
	op, err := s.boxes.SaveState(ctx, &controlv1.BoxRef{BoxId: box.GetId()})
	if err != nil {
		return nil, err
	}
	w, err := s.finish(ctx, "Save", op.GetId(), progress)
	if err != nil {
		return nil, err
	}
	box, err = s.box(ctx, op.GetBoxId())
	return &saveResult{BoxID: op.GetBoxId(), LastSavedAtMs: box.GetLastSavedAtMs(), OperationID: op.GetId(), Bytes: w.savedBytes}, err
}

func (s *Server) upgrade(ctx context.Context, ref string, progress progressFunc) (*upgradeResult, error) {
	box, err := s.runningBox(ctx, ref)
	if err != nil {
		return nil, err
	}
	if box.GetImage() == box.GetLatestImage() {
		return nil, errUpgradeCurrent
	}
	op, err := s.boxes.Rebase(ctx, &controlv1.RebaseRequest{BoxId: box.GetId()})
	if err != nil {
		return nil, err
	}
	if _, err = s.finish(ctx, "Upgrade", op.GetId(), progress); err != nil {
		return nil, err
	}
	box, err = s.box(ctx, op.GetBoxId())
	return &upgradeResult{BoxID: op.GetBoxId(), State: stateName(box.GetState()), Image: box.GetImage(), OperationID: op.GetId()}, err
}

func (s *Server) delete(ctx context.Context, ref string, progress progressFunc) (*deleteResult, error) {
	if ref == "" {
		return nil, errDeleteUnnamed
	}
	box, err := s.box(ctx, ref)
	if err != nil {
		return nil, err
	}
	if g := grantOf(ctx); g != nil && slices.Contains(g.Chosen, box.GetId()) {
		return nil, errDeleteChosen
	}
	op, err := s.boxes.Delete(ctx, &controlv1.BoxRef{BoxId: box.GetId()})
	if err != nil {
		return nil, err
	}
	if _, err = s.finish(ctx, "Delete", op.GetId(), progress); err != nil {
		return nil, err
	}
	return &deleteResult{BoxID: op.GetBoxId(), OperationID: op.GetId()}, nil
}

func (s *Server) usage(ctx context.Context) (*usageResult, error) {
	resp, err := s.boxes.Usage(ctx, &controlv1.UsageRequest{})
	if err != nil {
		return nil, err
	}
	return &usageResult{
		Today: toUsagePeriod(resp.GetToday()), Month: toUsagePeriod(resp.GetMonth()),
		DailyCapMicros: resp.GetDailyCapMicros(), DefaultCap: resp.GetDefaultCap(), RemainingTodayMicros: resp.GetRemainingTodayMicros(),
	}, nil
}

func (s *Server) finish(ctx context.Context, verb, id string, progress progressFunc) (*watchStream, error) {
	w := &watchStream{ctx: ctx, progress: progress}
	if err := s.boxes.WatchOperation(&controlv1.WatchOperationRequest{OperationId: id}, w); err != nil {
		return nil, err
	}
	if w.last.GetPhase() == controlv1.Phase_PHASE_FAILED {
		return nil, toolError(verb + " failed: " + w.last.GetDetail())
	}
	return w, nil
}

func (s *Server) runningBox(ctx context.Context, ref string, also ...controlv1.BoxState) (*controlv1.Box, error) {
	box, err := s.box(ctx, ref)
	switch {
	case err != nil:
		return nil, err
	case box == nil:
		return nil, toolError("The box is " + stateAbsent + ".")
	case box.GetState() == controlv1.BoxState_BOX_STATE_HIBERNATED && len(also) == 0:
		return nil, errAsleep
	case box.GetState() == controlv1.BoxState_BOX_STATE_UNSPECIFIED && len(also) == 0:
		return nil, errAbsent
	case box.GetState() != controlv1.BoxState_BOX_STATE_RUNNING && !slices.Contains(also, box.GetState()):
		return nil, toolError("The box is " + stateName(box.GetState()) + ".")
	}
	return box, nil
}

// box returns the caller's box whose id or name is ref, or without ref the first one, a grant's first chosen one before those it created; nil when the caller has none.
func (s *Server) box(ctx context.Context, ref string) (*controlv1.Box, error) {
	list, err := s.visible(ctx)
	if err != nil {
		return nil, err
	}
	if ref == "" {
		if g := grantOf(ctx); g != nil {
			if i := slices.IndexFunc(list, func(b *controlv1.Box) bool { return slices.Contains(g.Chosen, b.GetId()) }); i >= 0 {
				return list[i], nil
			}
		}
		if len(list) == 0 {
			return nil, nil
		}
		return list[0], nil
	}
	for _, b := range list {
		if b.GetId() == ref || b.GetName() == ref {
			return b, nil
		}
	}
	return nil, toolError(fmt.Sprintf("You have no box %q; box_list lists your boxes.", ref))
}

// startEnsure starts or wakes the box ref names; a grant's call names one of its boxes, and a box it created stays within its running cap.
func (s *Server) startEnsure(ctx context.Context, ref string) (*controlv1.EnsureResponse, error) {
	g := grantOf(ctx)
	if g == nil && ref == "" {
		return s.boxes.Ensure(ctx, &controlv1.EnsureRequest{})
	}
	box, err := s.box(ctx, ref)
	switch {
	case err != nil:
		return nil, err
	case box == nil:
		return nil, errNoGrantBox
	}
	if g != nil {
		ctx = boxes.WithStartCheck(ctx, func(ctx context.Context) error { return s.checkStart(ctx, g, box.GetId()) })
	}
	return s.boxes.Ensure(ctx, &controlv1.EnsureRequest{BoxId: box.GetId()})
}

// startCreate adds a box; a grant's call stays within its caps and records the box as the grant's before its machine starts.
func (s *Server) startCreate(ctx context.Context, req *controlv1.CreateBoxRequest) (*controlv1.EnsureResponse, error) {
	g := grantOf(ctx)
	if g == nil {
		return s.boxes.Create(ctx, req)
	}
	ctx = boxes.WithStartCheck(ctx, func(ctx context.Context) error { return s.checkStart(ctx, g, "") })
	record := func(ctx context.Context, box string) error { return s.grants.AddBox(ctx, g.ID, box) }
	return s.boxes.Create(boxes.WithAgent(ctx, record), req)
}

func (s *Server) checkStart(ctx context.Context, g *oauth.Grant, id string) error {
	if s.accounts != nil {
		if err := s.accounts.SyncUser(ctx, g.User); err != nil {
			return status.Error(codes.Unavailable, "reading the user's boxes failed")
		}
	}
	if id != "" {
		box, err := s.box(ctx, id)
		if err != nil {
			return err
		}
		if holdsMemory(box) || slices.Contains(g.Chosen, id) {
			return nil
		}
	}
	list, err := s.grantBoxes(ctx, g, nil)
	if err != nil {
		return err
	}
	if id == "" && len(list) >= g.MaxBoxes {
		return toolError(fmt.Sprintf("This client may keep %s at most; delete one of its boxes first.", countBoxes(g.MaxBoxes)))
	}
	return checkRunning(g, list)
}

// visible returns the caller's boxes, oldest first: for a grant, those it created and those the user chose for it.
func (s *Server) visible(ctx context.Context) ([]*controlv1.Box, error) {
	g := grantOf(ctx)
	if g == nil {
		resp, err := s.boxes.List(ctx, &controlv1.ListBoxesRequest{})
		return resp.GetBoxes(), err
	}
	return s.grantBoxes(ctx, g, g.Chosen)
}

// grantBoxes returns the boxes grant g created and those of chosen, oldest first.
func (s *Server) grantBoxes(ctx context.Context, g *oauth.Grant, chosen []string) ([]*controlv1.Box, error) {
	resp, err := s.boxes.List(ctx, &controlv1.ListBoxesRequest{})
	if err != nil {
		return nil, err
	}
	ids, err := s.grants.Boxes(ctx, g.ID)
	if err != nil {
		log.WithFunc("controlmcp.Server.grantBoxes").Errorf(ctx, err, "list the boxes of grant %s", g.ID)
		return nil, status.Error(codes.Unavailable, "reading the client's boxes failed")
	}
	return slices.DeleteFunc(resp.GetBoxes(), func(b *controlv1.Box) bool {
		return !slices.Contains(ids, b.GetId()) && !slices.Contains(chosen, b.GetId())
	}), nil
}

// watchStream receives WatchOperation events in-process as the caller in ctx.
type watchStream struct {
	grpc.ServerStream
	ctx      context.Context
	progress progressFunc

	last       *controlv1.OperationEvent
	savedBytes uint64
}

func (w *watchStream) Context() context.Context { return w.ctx }

func (w *watchStream) Send(ev *controlv1.OperationEvent) error {
	w.last = ev
	message := strings.ToLower(strings.TrimPrefix(ev.GetPhase().String(), "PHASE_")) + ": " + ev.GetDetail()
	if ev.GetTotalBytes() != 0 {
		message += fmt.Sprintf(" (%d/%d bytes)", ev.GetDoneBytes(), ev.GetTotalBytes())
		if ev.GetPhase() == controlv1.Phase_PHASE_SAVING {
			w.savedBytes = ev.GetTotalBytes()
		}
	}
	w.progress(message)
	return nil
}

// withArguments decodes raw into dst, refusing names outside the input schema, and runs fn.
func withArguments(raw jsontext.Value, dst any, fn toolFunc) (*toolResult, *mcpwire.Error) {
	if len(raw) != 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, dst, json.RejectUnknownMembers(true)); err != nil {
			return nil, &mcpwire.Error{Code: mcpwire.CodeInvalidParams, Message: "invalid arguments: " + err.Error()}
		}
	}
	out, err := fn()
	switch refusal, refused := errors.AsType[toolError](err); {
	case refused:
		return errorText(refusal.Error()), nil
	case internal(err):
		return nil, &mcpwire.Error{Code: mcpwire.CodeInternal, Message: status.Convert(err).Message()}
	case err != nil:
		return errorText(status.Convert(err).Message()), nil
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, &mcpwire.Error{Code: mcpwire.CodeInternal, Message: "encode result"}
	}
	return &toolResult{Content: []textContent{{Type: textType, Text: string(data)}}, StructuredContent: out}, nil
}

func errorText(text string) *toolResult {
	return &toolResult{Content: []textContent{{Type: textType, Text: text}}, IsError: true}
}

// internal reports a Boxes failure the model cannot act on.
func internal(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.Internal, codes.Unknown, codes.DataLoss:
		return true
	default:
		return false
	}
}

func toUsagePeriod(p *controlv1.UsagePeriod) usagePeriod {
	out := usagePeriod{
		SinceMs: p.GetSinceMs(), Requests: p.GetRequests(), PromptTokens: p.GetPromptTokens(), CompletionTokens: p.GetCompletionTokens(),
		TotalTokens: p.GetTotalTokens(), CostMicros: p.GetCostMicros(),
	}
	for _, m := range p.GetModels() {
		out.Models = append(out.Models, modelUsage{
			Model: m.GetModel(), Requests: m.GetRequests(), PromptTokens: m.GetPromptTokens(), CompletionTokens: m.GetCompletionTokens(),
			TotalTokens: m.GetTotalTokens(), CostMicros: m.GetCostMicros(),
		})
	}
	return out
}

func grantOf(ctx context.Context) *oauth.Grant {
	g, _ := ctx.Value(grantKey{}).(*oauth.Grant)
	return g
}

// checkRunning refuses to start another box of grant g while list, the boxes it created, holds its running cap.
func checkRunning(g *oauth.Grant, list []*controlv1.Box) error {
	if running := len(slices.DeleteFunc(list, func(b *controlv1.Box) bool { return !holdsMemory(b) })); running >= g.MaxRunning {
		return toolError(fmt.Sprintf("This client may run %s at once; hibernate one of its boxes first.", countBoxes(g.MaxRunning)))
	}
	return nil
}

// holdsMemory reports whether a box counts against a running cap.
func holdsMemory(b *controlv1.Box) bool {
	switch b.GetState() {
	case controlv1.BoxState_BOX_STATE_STARTING, controlv1.BoxState_BOX_STATE_RUNNING, controlv1.BoxState_BOX_STATE_HIBERNATING, controlv1.BoxState_BOX_STATE_FAILED:
		return true
	default:
		return false
	}
}

func countBoxes(n int) string {
	if n == 1 {
		return "1 box"
	}
	return fmt.Sprintf("%d boxes", n)
}

func stateName(state controlv1.BoxState) string {
	if state == controlv1.BoxState_BOX_STATE_UNSPECIFIED {
		return stateAbsent
	}
	return strings.ToLower(strings.TrimPrefix(state.String(), "BOX_STATE_"))
}

func restartedNote(atMs int64) string {
	at := time.UnixMilli(atMs).UTC().Format(time.RFC3339)
	return "The box could not resume where it left off and restarted from its disk at " + at +
		": files on disk are kept, but programs that were running and changes not yet saved to disk were lost."
}
