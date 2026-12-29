package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/sdk/go/wire"
)

// Trust is per group and is restricted to card ingestion. A monitoring app
// never gains peer-bot privileges from this setting.
func (c extConfig) groupRoutes() (map[string][]string, map[string]string, error) {
	if c.WarningCount < 0 || c.WarningDuration < 0 || c.WarningCount > 10080 || c.WarningDuration > 10080 || c.WarningWindow > 10080 || (c.WarningCount > 0 && c.WarningWindow < 1) {
		return nil, nil, fmt.Errorf("warning counts and minutes must be 0–10080, with at least one minute for count escalation")
	}
	var alerts map[string][]string
	var incidents map[string]string
	if strings.TrimSpace(c.AlertGroupsJSON) != "" && json.Unmarshal([]byte(c.AlertGroupsJSON), &alerts) != nil {
		return nil, nil, fmt.Errorf("expected a JSON object mapping group IDs to alert bot ID lists")
	}
	if strings.TrimSpace(c.IncidentGroupsJSON) != "" && json.Unmarshal([]byte(c.IncidentGroupsJSON), &incidents) != nil {
		return nil, nil, fmt.Errorf("expected a JSON object mapping incident group IDs to alert sources")
	}
	for chat, ids := range alerts {
		if !strings.HasPrefix(chat, "oc_") || !userOpenIDSafeRe.MatchString(chat) || len(ids) == 0 {
			return nil, nil, fmt.Errorf("each alert group requires a valid chat ID and at least one sender")
		}
		for _, id := range ids {
			if !userOpenIDSafeRe.MatchString(id) || !(strings.HasPrefix(id, "ou_") || strings.HasPrefix(id, "cli_")) || id == c.AppID {
				return nil, nil, fmt.Errorf("use another bot’s open_id or app_id for each alert sender")
			}
		}
	}
	for chat := range incidents {
		link := c.incidentBinding(chat)
		if !userOpenIDSafeRe.MatchString(chat) || link == nil || len(alerts[chat]) != 0 || (link.alertChatID != "" && (len(alerts[link.alertChatID]) == 0 || !validAlertID.MatchString(link.incidentID))) {
			return nil, nil, fmt.Errorf("incident groups must be separate from alert groups and reference a configured group and instance")
		}
	}
	return alerts, incidents, nil
}

func (a *alertTopic) description() string {
	return fmt.Sprintf("告警实例 %s · %s · %s · %d 次通知\n%s", a.ID, a.Severity, a.Status, a.Count, a.Summary)
}

func (b *feishuBot) trustedAlertSender(chat string, senders ...string) bool {
	b.mu.Lock()
	ownID, appID := b.botOpenID, b.appID
	b.mu.Unlock()
	trusted := false
	for _, sender := range senders {
		if sender == "" {
			continue
		}
		if sender == ownID || sender == appID {
			return false
		}
		if slices.Contains(b.alertGroups[chat], sender) {
			trusted = true
		}
	}
	return trusted
}

func (b *feishuBot) ingestAlert(ctx context.Context, chat, id, created, raw string) error {
	if id == "" || len(b.alertGroups[chat]) == 0 || b.isChatBlocked(chat) {
		return nil
	}
	ms, _ := strconv.ParseInt(created, 10, 64)
	topic, err := b.store.recordAlert(chat, id, raw, ms, "")
	if err != nil || topic == nil {
		return err
	}
	return b.notifyAlert(ctx, chat, topic.ID, b.now().UnixMilli())
}

func (b *feishuBot) notifyAlert(ctx context.Context, chat, incident string, now int64) error {
	if b.isChatBlocked(chat) || len(b.alertGroups[chat]) == 0 {
		return nil
	}
	topic, err := b.store.claimAlert(chat, incident, now, b.cfg)
	if err != nil || topic == nil {
		return err
	}
	id := topic.RootMessageID
	source := "alert_critical"
	if topic.Severity == "WARNING" {
		source = "alert_warning"
	}
	event := buildOncallTriggerAssistantEvent(oncallTriggerEventInput{
		TriggerSource: source, ChatID: chat, ChatType: "group", MessageID: id, SenderName: "告警机器人", TriggerText: topic.description(),
	}, b.cfg)
	event.Severity = wire.AssistantEventSeverityWarning
	reminder := ""
	if topic.Severity == "P0" || topic.Severity == "P1" {
		event.Severity = wire.AssistantEventSeverityCritical
		reminder = "Notify the owner in the main conversation. "
	}
	event.Title = truncRunes("[诊断助手触发] "+topic.Severity+" · "+topic.Summary, 180)
	event.ActionHint = truncRunes(reminder+"For this instance only, request feishuoncall_dispatch(skip_persona_event=true) with the original message_id. Do not call feishuoncall_reply. "+buildOncallJobActionHint(b.cfg), 480)
	if b.sender == nil {
		err = fmt.Errorf("main conversation unavailable")
	} else {
		_, err = b.sender.sendEvent(ctx, conversationTarget{chatID: chat}, event)
	}
	if err != nil {
		if releaseErr := b.store.ReleaseAlertNotification(chat, id); releaseErr != nil {
			return releaseErr
		}
	}
	return err
}

const (
	maxAlertHistoryPages         = 20
	maxAlertHistoryWindowPages   = 200
	maxAlertHistoryCursorTokens  = 256
	maxAlertHistoryCursorRetries = 3
)

type alertPollState struct {
	since           int64
	windowStart     int64
	windowEnd       int64
	pageToken       string
	seenTokens      map[string]struct{}
	windowPages     int
	observedHorizon int64
	cursorFailures  int
}

func (st *alertPollState) resetCursor() {
	st.windowStart = 0
	st.windowEnd = 0
	st.pageToken = ""
	st.seenTokens = nil
	st.windowPages = 0
	st.observedHorizon = 0
	st.cursorFailures = 0
}

func (st *alertPollState) fallbackSince(chunkMaxItemSec int64) int64 {
	next := st.since
	if st.observedHorizon > next {
		next = st.observedHorizon
	}
	if chunkMaxItemSec > next {
		next = chunkMaxItemSec
	}
	if st.windowEnd > 0 && next > st.windowEnd {
		next = st.windowEnd
	}
	return next
}

// Some apps only expose bot cards through chat history. Use the same bot
// identity, trust checks and message IDs as the live subscription.
func (b *feishuBot) pollAlerts(ctx context.Context, chat string, start, end int64) error {
	st := &alertPollState{since: start}
	_, err := b.pollAlertsState(ctx, chat, st, end)
	return err
}

// pollAlertsState fetches up to maxAlertHistoryPages pages for chat, resuming
// an unfinished fixed [windowStart, windowEnd] cursor when present instead of
// skipping unfinished boundary seconds. Pending alerts are evaluated up to the
// observed message timestamp horizon on each tick; once a window finishes, the
// cursor clears and st.since advances to max(0, qEnd-5).
func (b *feishuBot) pollAlertsState(ctx context.Context, chat string, st *alertPollState, now int64) (bool, error) {
	if st == nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if b.isChatBlocked(chat) || len(b.alertGroups[chat]) == 0 {
		st.resetCursor()
		next := now - 5
		if next < 0 {
			next = 0
		}
		st.since = next
		return false, nil
	}
	resuming := st.pageToken != ""
	qStart, qEnd := st.since, now
	if qEnd < qStart {
		qEnd = qStart
	}
	windowPages := 0
	horizon := int64(0)
	seen := map[string]struct{}{}
	params := map[string]string{
		"container_id_type": "chat",
		"container_id":      chat,
		"sort_type":         "ByCreateTimeAsc",
		"page_size":         "50",
	}
	if resuming {
		qStart = st.windowStart
		qEnd = st.windowEnd
		windowPages = st.windowPages
		horizon = st.observedHorizon
		seen = maps.Clone(st.seenTokens)
		if seen == nil {
			seen = map[string]struct{}{}
		}
		params["page_token"] = st.pageToken
	}
	params["start_time"] = strconv.FormatInt(qStart, 10)
	params["end_time"] = strconv.FormatInt(qEnd, 10)

	handleError := func(err error, chunkMaxItemSec int64, permanent bool) (bool, error) {
		if !resuming || errors.Is(err, context.Canceled) {
			return false, err
		}
		if permanent || errors.Is(err, errLarkRejected) {
			st.since = st.fallbackSince(chunkMaxItemSec)
			st.resetCursor()
			return false, err
		}
		st.cursorFailures++
		if st.cursorFailures >= maxAlertHistoryCursorRetries {
			st.since = st.fallbackSince(chunkMaxItemSec)
			st.resetCursor()
		}
		return false, err
	}

	var chunkMaxItemSec int64
	var nextToken string
	truncated := false
	pagesFetched := 0
	for pageNum := 0; ; pageNum++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if b.isChatBlocked(chat) || len(b.alertGroups[chat]) == 0 {
			st.resetCursor()
			next := now - 5
			if next < 0 {
				next = 0
			}
			st.since = next
			return false, nil
		}
		page, err := b.larkAPI(ctx, "GET", "/open-apis/im/v1/messages", params, nil)
		if err != nil {
			return handleError(err, chunkMaxItemSec, false)
		}
		items, ok := page["items"].([]any)
		if !ok {
			return handleError(fmt.Errorf("missing group history"), chunkMaxItemSec, true)
		}
		pagesFetched++
		for _, item := range items {
			m, _ := item.(map[string]any)
			ms, _ := strconv.ParseInt(strField(m, "create_time"), 10, 64)
			if ms > 0 {
				if sec := ms / 1000; sec > chunkMaxItemSec {
					chunkMaxItemSec = sec
				}
			}
			if !b.trustedHistoryCard(chat, m) {
				continue
			}
			body, _ := m["body"].(map[string]any)
			if _, err := b.store.recordAlert(chat, strField(m, "message_id"), strField(body, "content"), ms, ""); err != nil {
				return false, err
			}
		}
		if page["has_more"] != true {
			break
		}
		token := strField(page, "page_token")
		if token == "" {
			return handleError(fmt.Errorf("invalid group history cursor"), chunkMaxItemSec, true)
		}
		if _, dup := seen[token]; dup {
			return handleError(fmt.Errorf("invalid group history cursor"), chunkMaxItemSec, true)
		}
		if pageNum+1 >= maxAlertHistoryPages {
			if chunkMaxItemSec <= 0 {
				return handleError(fmt.Errorf("group history exceeded maximum page limit"), 0, true)
			}
			seen[token] = struct{}{}
			nextToken = token
			truncated = true
			break
		}
		seen[token] = struct{}{}
		params["page_token"] = token
	}

	effectiveHorizon := horizon
	if chunkMaxItemSec > effectiveHorizon {
		effectiveHorizon = chunkMaxItemSec
	}
	if effectiveHorizon > qEnd {
		effectiveHorizon = qEnd
	}
	evalEnd := qEnd
	if truncated {
		evalEnd = effectiveHorizon
		if evalEnd < qStart {
			evalEnd = qStart
		}
	}
	// Process recoveries from all fetched pages before escalating, even on a quiet tick.
	ids, err := b.store.pendingAlerts(chat, b.createdAt.Unix()*1000)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := b.notifyAlert(ctx, chat, id, evalEnd*1000); err != nil {
			return false, err
		}
	}
	if !truncated {
		next := qEnd - 5
		if next < 0 {
			next = 0
		}
		st.resetCursor()
		st.since = next
		return false, nil
	}
	totalPages := windowPages + pagesFetched
	if totalPages >= maxAlertHistoryWindowPages || len(seen) >= maxAlertHistoryCursorTokens {
		if effectiveHorizon > qStart {
			st.resetCursor()
			st.since = effectiveHorizon
			return true, nil
		}
		st.resetCursor()
		return false, fmt.Errorf("group history exceeded maximum page limit")
	}
	st.windowStart = qStart
	st.windowEnd = qEnd
	st.pageToken = nextToken
	st.seenTokens = seen
	st.windowPages = totalPages
	st.observedHorizon = effectiveHorizon
	st.cursorFailures = 0
	return true, nil
}

func (b *feishuBot) pollAlertGroupsTick(ctx context.Context, states map[string]*alertPollState, now int64) {
	for chat, st := range states {
		if ctx.Err() != nil {
			return
		}
		truncated, err := b.pollAlertsState(ctx, chat, st, now)
		if err != nil {
			log.Printf("[feishu-oncall] alert history unavailable (%T), check bot membership and read permission", err)
			continue
		}
		if truncated {
			log.Printf("[feishu-oncall] alert history reached page cap; preserving continuation cursor to drain backlog")
		}
	}
}

func (b *feishuBot) watchGroups(ctx context.Context, stop <-chan struct{}) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	_, incidents, _ := b.cfg.groupRoutes()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	states := make(map[string]*alertPollState, len(b.alertGroups))
	for chat := range b.alertGroups {
		states[chat] = &alertPollState{since: b.createdAt.Unix()}
	}
	for {
		// Config may be saved after invitation, or before the source card arrives.
		for chat := range incidents {
			if ctx.Err() != nil {
				return
			}
			if b.isChatBlocked(chat) {
				continue
			}
			if c, err := b.incidentCase(chat); err != nil || c != nil {
				continue
			}
			if name, kind := b.lookupChat(ctx, chat); kind == "group" {
				if err := b.HandleBotAddedEvent(ctx, map[string]any{"chat_id": chat, "name": name}); err == nil {
					delete(incidents, chat)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			b.pollAlertGroupsTick(ctx, states, now.Unix())
		}
	}
}

// A mention may beat history polling. Fetch only the quoted card and check
// both conversation and sender again before accepting its content.
func (b *feishuBot) mentionedAlert(ctx context.Context, chat, message, parent, root string) (*alertTopic, error) {
	a, err := b.referencedAlert(chat, message, parent, root)
	if err != nil || a != nil {
		return a, err
	}
	for _, id := range []string{parent, root} {
		if !strings.HasPrefix(id, "om_") || !userOpenIDSafeRe.MatchString(id) {
			continue
		}
		data, err := b.larkAPI(ctx, "GET", "/open-apis/im/v1/messages/"+id, nil, nil)
		if err != nil {
			continue
		}
		items, _ := data["items"].([]any)
		for _, item := range items {
			m, _ := item.(map[string]any)
			if strField(m, "message_id") != id || !b.trustedHistoryCard(chat, m) {
				continue
			}
			body, _ := m["body"].(map[string]any)
			ms, _ := strconv.ParseInt(strField(m, "create_time"), 10, 64)
			a, err := b.store.RecordMentionedAlert(chat, id, strField(body, "content"), ms, message)
			if err != nil {
				return nil, err
			}
			if a != nil {
				return a, b.store.ReferenceAlert(chat, message, id)
			}
		}
		if parent == root {
			break
		}
	}
	return nil, nil
}

// Feishu also sets thread_id on a top-level card once it has replies.
func alertThreadReply(thread, parent, root string) bool {
	return thread != "" && (parent != "" || root != "")
}

func (b *feishuBot) trustedHistoryCard(chat string, m map[string]any) bool {
	if m["deleted"] == true || strField(m, "chat_id") != chat || strField(m, "msg_type") != "interactive" || alertThreadReply(strField(m, "thread_id"), strField(m, "parent_id"), strField(m, "root_id")) || b.isChatBlocked(chat) {
		return false
	}
	sender, _ := m["sender"].(map[string]any)
	kind := strField(sender, "sender_type")
	return (kind == "app" || kind == "bot") && b.trustedAlertSender(chat, strField(sender, "id"), strField(sender, "open_bot_id"))
}

// Reference resolution never uses chat recency, titles or a rule ID.
func (b *feishuBot) referencedAlert(chat, message string, refs ...string) (*alertTopic, error) {
	if len(b.alertGroups[chat]) == 0 {
		return nil, nil
	}
	for _, id := range refs {
		if id == "" {
			continue
		}
		a, err := b.store.AlertByMessage(chat, id)
		if err != nil {
			return nil, err
		}
		if a != nil {
			if message != "" && message != id {
				if err := b.store.ReferenceAlert(chat, message, id); err != nil {
					return nil, err
				}
			}
			return a, nil
		}
	}
	return nil, nil
}

func (b *feishuBot) alertCase(a *alertTopic, thread string, explicit *oncallCase) (*oncallCase, error) {
	if a == nil {
		return explicit, nil
	}
	if explicit != nil && a.CaseID != explicit.ID {
		return nil, fmt.Errorf("case does not belong to this alert")
	}
	if a.CaseID == "" {
		return nil, nil
	}
	c, err := b.store.GetCase(a.CaseID)
	if err != nil {
		return nil, err
	}
	if c == nil || c.ChatID != a.ChatID || c.ThreadID != "" && c.ThreadID != thread {
		return nil, fmt.Errorf("alert case not in this conversation")
	}
	return c, nil
}
