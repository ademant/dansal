package main

import "net/http"

// Fields that name a person behind a record — who edited it last, who
// suggested an event — are for signed-in callers only (#2437). Every handler
// that answers anonymous requests with one of these types passes it through
// hidePeople; TestAnonymousReadsHidePeople walks all GET routes.

// peopleHider is a response type with such fields.
type peopleHider interface{ hidePeople() }

// hidePeople blanks the personal fields of vs for a caller without a login.
// The response then depends on the login, which Vary tells shared caches.
func hidePeople[T any, P interface {
	*T
	peopleHider
}](w http.ResponseWriter, r *http.Request, vs ...T) []T {
	w.Header().Add("Vary", "Authorization")
	if _, role := callerFromRequest(r); role != "" {
		return vs
	}
	for i := range vs {
		P(&vs[i]).hidePeople()
	}
	return vs
}

func hideAll[T any, P interface {
	*T
	peopleHider
}](vs []T) {
	for i := range vs {
		P(&vs[i]).hidePeople()
	}
}

func (l *Location) hidePeople() {
	l.UpdatedBy = ""
	hideAll(l.Children)
}

func (o *Organization) hidePeople()   { o.UpdatedBy = "" }
func (m *Musician) hidePeople()       { m.UpdatedBy = "" }
func (i *Instructor) hidePeople()     { i.UpdatedBy = "" }
func (e *TimetableEntry) hidePeople() { e.UpdatedBy = "" }

func (e *Event) hidePeople() {
	e.hideEditors()
	e.SuggesterEmail, e.SuggesterName = "", ""
	e.PendingEditJSON, e.PendingEditSubmittedAt = "", ""
}

// hideEditors leaves the suggester's own fields, for the manage link they hold.
func (e *Event) hideEditors() {
	e.ChangedBy = ""
	if e.Location != nil {
		e.Location.hidePeople()
	}
	hideAll(e.Locations)
	hideAll(e.Musicians)
	hideAll(e.Instructors)
	hideAll(e.Timetable)
}
