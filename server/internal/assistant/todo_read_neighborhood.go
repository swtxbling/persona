package assistant

import (
	"github.com/nwverse/persona/server/internal/assistant/todo/projection"
	"github.com/nwverse/persona/server/internal/db"
)

// Membership indexes follow the same lock and write order as the to-do book.
type todoMembership map[string]map[string]struct{}

func (m *todoMembership) add(key, id string) {
	if *m == nil {
		*m = make(todoMembership)
	}
	group := (*m)[key]
	if group == nil {
		group = make(map[string]struct{})
		(*m)[key] = group
	}
	group[id] = struct{}{}
}

func (m todoMembership) remove(key, id string) {
	delete(m[key], id)
	if len(m[key]) == 0 {
		delete(m, key)
	}
}

// indexTodoLocked records or removes the indexed facts of a to-do. The book lock is held.
func (b *todoBook) indexTodoLocked(t *Todo, add bool) {
	index := func(m *todoMembership, key string) {
		if add {
			m.add(key, t.ID)
		} else {
			m.remove(key, t.ID)
		}
	}
	if t.PartOf != "" && t.PartOf != t.ID {
		index(&b.childrenByTodo, t.PartOf)
	}
	if t.DoneAt != nil {
		for _, key := range todoRelatedKeys(t) {
			index(&b.closedByRelation, key)
		}
	} else if t.Kind != db.KindConcern {
		for _, key := range todoWorkRelatedKeys(t) {
			index(&b.openByWorkRelation, key)
		}
	}
}

func todoRelatedKeys(t *Todo) []string {
	return projection.RelatedKeys(projection.Facts{Title: t.Title, PlanID: t.PlanID, PRURL: t.PRURL})
}

func todoWorkRelatedKeys(t *Todo) []string {
	return projection.WorkRelatedKeys(projection.Facts{Title: t.Title, PRURL: t.PRURL})
}

// todoSupersededFor follows the related-work keys of the failed starts in rows.
func (s *Service) todoSupersededFor(rows []listedTodo) map[string]bool {
	s.todos.mu.RLock()
	defer s.todos.mu.RUnlock()
	out := make(map[string]bool)
	for i := range rows {
		row := &rows[i]
		if row.StartError != "" && !row.Cancelled() && s.todos.supersededLocked(&row.Todo) {
			out[row.ID] = true
		}
	}
	return out
}

func (b *todoBook) supersededLocked(t *Todo) bool {
	if t == nil || t.Cancelled() {
		return false
	}
	if t.DoneAt != nil && b.supersededByClosedLocked(t) {
		return true
	}
	return b.supersededByWorkLocked(t)
}

func (b *todoBook) supersededByClosedLocked(t *Todo) bool {
	keys := todoRelatedKeys(t)
	seen := make(map[string]bool)
	visited := map[string]bool{t.ID: true}
	for len(keys) > 0 {
		key := keys[len(keys)-1]
		keys = keys[:len(keys)-1]
		if seen[key] {
			continue
		}
		seen[key] = true
		for id := range b.closedByRelation[key] {
			if visited[id] {
				continue
			}
			visited[id] = true
			related := b.todos[id]
			if related == nil || related.Cancelled() {
				continue
			}
			if related.StartError == "" {
				return true
			}
			keys = append(keys, todoRelatedKeys(related)...)
		}
	}
	return false
}

func (b *todoBook) supersededByWorkLocked(t *Todo) bool {
	keys := todoWorkRelatedKeys(t)
	seen := make(map[string]bool)
	visited := map[string]bool{t.ID: true}
	visit := func(id string) bool {
		if visited[id] {
			return false
		}
		visited[id] = true
		related := b.todos[id]
		if related == nil || related.Cancelled() || (related.DoneAt == nil && related.Kind == db.KindConcern) {
			return false
		}
		if related.StartError == "" {
			return true
		}
		keys = append(keys, todoWorkRelatedKeys(related)...)
		return false
	}
	for len(keys) > 0 {
		key := keys[len(keys)-1]
		keys = keys[:len(keys)-1]
		if seen[key] {
			continue
		}
		seen[key] = true
		for id := range b.openByWorkRelation[key] {
			if visit(id) {
				return true
			}
		}
		for id := range b.closedByRelation[key] {
			if visit(id) {
				return true
			}
		}
	}
	return false
}
