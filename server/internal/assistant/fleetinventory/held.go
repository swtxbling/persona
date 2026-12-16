package fleetinventory

import (
	"cmp"
	"sort"

	"github.com/nwverse/persona/server/internal/proto"
)

// AwaitingReply returns the rows of list eligible for reply reminders, always returning a non-nil
// slice so callers distinguish an empty published list from an unpublished machine.
func AwaitingReply(list []proto.Session) []proto.Session {
	out := []proto.Session{}
	for i := range list {
		if list[i].AwaitsReply && list[i].State == proto.StateIdle {
			out = append(out, list[i])
		}
	}
	return out
}

// AddHeldRows keeps held messages reachable when their Agent is absent from a complete node list.
// It updates heldRows in place under the caller's lock: a live listed row always wins, and the
// display-only placeholder is removed once no message is held for it.
func AddHeldRows(
	heldRows *map[string]map[string]proto.Session,
	machine string,
	list []proto.Session,
	held map[string][]proto.UndeliveredMessage,
	snapshot func(proto.Session) proto.Session,
) []proto.Session {
	if len(held) == 0 {
		delete(*heldRows, machine)
		return list
	}
	previous := (*heldRows)[machine]
	next := make(map[string]proto.Session, len(held))
	listed := make(map[string]bool, len(list))
	for i := range list {
		sid := list[i].SessionID
		listed[sid] = true
		if len(held[sid]) > 0 {
			next[sid] = snapshot(list[i])
		}
	}
	missing := make([]string, 0, len(held))
	for sid, messages := range held {
		if len(messages) > 0 && !listed[sid] {
			missing = append(missing, sid)
		}
	}
	sort.Strings(missing)
	for _, sid := range missing {
		if row, ok := previous[sid]; ok {
			next[sid] = row
			list = append(list, snapshot(row))
		} else {
			list = append(list, proto.Session{MachineID: machine, SessionID: sid, Status: proto.StatusOffline})
		}
	}
	if len(next) == 0 {
		delete(*heldRows, machine)
	} else {
		if *heldRows == nil {
			*heldRows = map[string]map[string]proto.Session{}
		}
		(*heldRows)[machine] = next
	}
	return list
}

// ClearStoppedAgentFromAssistant strips terminal stopped-agent read-only capabilities that an older
// node mistakenly applied to a non-default manager's offline assistant conversation.
func ClearStoppedAgentFromAssistant(row *proto.Session) {
	if row == nil || !row.Assistant || row.LogicalPlaceholder || row.PaneID != "" || row.SourceKind != "" {
		return
	}
	if row.Status != proto.StatusOffline && row.Status != proto.StatusInterrupted {
		return
	}
	c := row.Capabilities
	if c == nil || !c.Read || c.Send || !c.Terminal {
		return
	}
	caps := *c
	caps.Send = true
	caps.Interrupt = true
	caps.Approve = true
	caps.Terminal = false
	caps.StopCause = ""
	row.Capabilities = &caps
	row.ReadOnlyReason = ""
}

// ApplySupervisedQuietUnread keeps opt-in supervisor-digested task sessions out of Unread while
// preserving Needs you escalations, awaiting-reply questions, and sessions the owner replied to.
func ApplySupervisedQuietUnread(mid string, list []proto.Session, digested func(mid, sid string) bool) {
	if len(list) == 0 || digested == nil {
		return
	}
	for i := range list {
		row := &list[i]
		if row.Assistant || row.SessionID == "" {
			continue
		}
		if row.State == proto.StateNeedsYou || row.PendingInteractions > 0 || row.Status == proto.StatusBlocked || row.AwaitsReply {
			continue
		}
		if !digested(mid, row.SessionID) {
			continue
		}
		if row.State == proto.StateUnread {
			row.State = proto.StateIdle
		}
		if row.Todo != nil {
			t := *row.Todo
			t.Supervised = true
			row.Todo = &t
		} else if ct := row.CompletedTodo(); ct != nil {
			t := *ct
			t.Supervised = true
			row.SetCompletedTodo(&t)
		}
	}
}

// FilterPublishedRows removes hidden sessions and review worktrees from a machine's published list.
func FilterPublishedRows(machine string, list []proto.Session, hide map[[2]string]bool, reviewWorktrees map[string]bool) []proto.Session {
	if len(hide) == 0 && len(reviewWorktrees) == 0 {
		return list
	}
	kept := make([]proto.Session, 0, len(list))
	for _, sess := range list {
		if !hide[[2]string{machine, sess.SessionID}] && !reviewWorktrees[cmp.Or(sess.WorkspaceCwd, sess.Cwd)] {
			kept = append(kept, sess)
		}
	}
	return kept
}

// ClassifyTurnError refines TurnErrorKind on row after turn error codes and upstream marks are set.
func ClassifyTurnError(row *proto.Session, isUserError func(string) bool, isTransient func(string) bool) {
	if row.TurnError == "" {
		return
	}
	if proto.UnrecoverableTurnErrorCode(row.TurnError) != "" {
		row.TurnErrorKind = proto.TurnErrorUnrecoverable
	}
	if row.TurnErrorCode == proto.TurnErrorModelFallbackUnavailable {
		row.TurnErrorKind = proto.TurnErrorUser
	}
	if row.TurnErrorKind == "" && isUserError(row.TurnErrorCode) && !isTransient(row.TurnError) {
		row.TurnErrorKind = proto.TurnErrorUser
	}
}

// HiddenSessionIDs returns sorted session IDs hidden on machine for archived digest calculation.
func HiddenSessionIDs(machine string, hide map[[2]string]bool) []string {
	var hidden []string
	for k := range hide {
		if k[0] == machine {
			hidden = append(hidden, k[1])
		}
	}
	sort.Strings(hidden)
	return hidden
}

// FilterArchivedRows omits hidden sessions from machine's archived rows.
func FilterArchivedRows(machine string, rows []proto.Session, hide map[[2]string]bool) []proto.Session {
	out := make([]proto.Session, 0, len(rows))
	for _, r := range rows {
		if !hide[[2]string{machine, r.SessionID}] {
			out = append(out, r)
		}
	}
	return out
}
