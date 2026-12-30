// The prose a ticket result arrives as.
//
// A tools/call answer is structured JSON; a conversation on a phone is not a
// JSON viewer. This file is the whole of the conversion, and it is deliberately
// lossy in one direction only: the facts of the result survive, the shapes
// don't. What a person should read out of a ticket move is what moved, from
// where to where, and what happens next — and for `complete`, which of the two
// endings it had: the sentence therefore starts with whether the merge
// happened or the project's checks stopped it, because that is the one line
// worth reading on a phone and everything else is detail under it.
//
// The endpoint may attach those facts as `structuredContent` in the contract
// below (documented in the README, so the other mailbox's ticket can implement
// to it). An endpoint that attaches nothing gets its text blocks passed
// through — still prose, because a text block is text, and a non-text block
// (an image, a resource) is named as such rather than dumped. What never
// happens anywhere in here is a JSON object reaching the conversation.
//
// The contract (structuredContent of a tools/call result):
//
//	{
//	  "id":      "7c4eacc0",        // the task the call acted on, when there is one
//	  "title":   "fix header row",   // its header row
//	  "project": "orc.man",          // the project it lives in
//	  "agent":   "coder",            // the agent it names, when it names one
//	  "from":    "active",           // where the task moved from
//	  "to":      "complete",         // ...to
//	  "merged":  true,               // complete: did the merge happen
//	  "checks":  "build failed: …",  // complete: the checks' reason, when they stopped it
//	  "summary": "…",                // one sentence in orc.ai's own words
//	  "next":    "the runner pushes the branch" // what orc.ai will do next
//	}
package orcai

import (
	"encoding/json"
	"strings"
)

// callResult is one tools/call result: the content blocks, the optional
// structured facts, and the error mark.
type callResult struct {
	Content  []contentBlock  `json:"content"`
	RawFacts json.RawMessage `json:"structuredContent"`
	IsError  bool            `json:"isError"`

	facts *taskFacts
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// taskFacts is the structured contract above. Unknown fields are ignored: the
// endpoint may carry more about a task than this file knows how to say.
type taskFacts struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Project string `json:"project"`
	Agent   string `json:"agent"`
	From    string `json:"from"`
	To      string `json:"to"`
	Merged  *bool  `json:"merged"`
	Checks  string `json:"checks"`
	Summary string `json:"summary"`
	Next    string `json:"next"`
}

// decodeCallResult reads a tools/call result payload and its facts. A
// structuredContent that does not decode is kept out and the text blocks stand
// in for it — a result this shape-mismatched still has to reach the model as
// something readable, and the raw JSON is the one thing it must not be.
func decodeCallResult(raw json.RawMessage) (*callResult, error) {
	var res callResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	if len(res.RawFacts) > 0 {
		var f taskFacts
		if json.Unmarshal(res.RawFacts, &f) == nil && !f.empty() {
			res.facts = &f
		}
	}
	return &res, nil
}

func (f *taskFacts) empty() bool { return *f == taskFacts{} }

// text is the result's text blocks joined — prose when the endpoint writes
// prose, and never a serialization of anything: a non-text block is named
// rather than passed through, because a base64 PNG in a tool result is a
// hundred times the token for zero information.
func (r *callResult) text() string {
	var parts []string
	for _, b := range r.Content {
		switch strings.TrimSpace(b.Type) {
		case "text":
			if t := strings.TrimSpace(b.Text); t != "" {
				parts = append(parts, t)
			}
		case "":
			// A block that did not name its type is passed only if it carried
			// text: that is what reading it would look for anyway.
			if t := strings.TrimSpace(b.Text); t != "" {
				parts = append(parts, t)
			}
		default:
			parts = append(parts, "["+strings.TrimSpace(b.Type)+" not shown]")
		}
	}
	return strings.Join(parts, " ")
}

// nameList is the catalog shape inside a structured result: `projects` and
// `agents` answer with their names under the field their command is named for.
func (r *callResult) nameList() []string {
	if len(r.RawFacts) == 0 {
		return nil
	}
	var l struct {
		Projects []string `json:"projects"`
		Agents   []string `json:"agents"`
	}
	if json.Unmarshal(r.RawFacts, &l) != nil {
		return nil
	}
	if len(l.Projects) > 0 {
		return l.Projects
	}
	return l.Agents
}

// render turns a successful result into the sentences the model reads.
//
// With facts, the sentence order is: the verdict (`complete` only, and it
// comes first exactly because it is the line worth reading), the task it was
// about and where it moved, then what orc.ai does next. Without facts, the
// endpoint's own text stands, and with neither the truth is said plainly: it
// ran and said nothing.
func render(name string, res *callResult) string {
	f := res.facts

	// complete is the one command whose result is a fork the person must not
	// have to hunt for: merged, or stopped by the project's checks. Start the
	// answer there whenever the facts carry the fork at all.
	if f != nil && name == "complete" {
		verdict := ""
		switch {
		case f.Merged != nil && *f.Merged:
			verdict = "Merged."
		case strings.TrimSpace(f.Checks) != "":
			verdict = "Not merged: the project's checks stopped it — " + sentence(strings.TrimSpace(f.Checks))
		case f.Merged != nil:
			verdict = "Not merged."
		}
		if verdict != "" {
			out := verdict
			if mid := moveLine(f); mid != "" {
				out += " " + mid
			}
			return addNext(out, f)
		}
	}

	var pieces []string
	if f != nil {
		// Summary first when the endpoint wrote one; the move names the same
		// task from the other side — what it is and where it went — and a
		// command with both reads as "Created. task 7c4eacc0 (…) moved
		// backlog → active." which is exactly the two facts, in that order.
		if s := strings.TrimSpace(f.Summary); s != "" {
			pieces = append(pieces, sentence(s))
		}
		if m := moveLine(f); m != "" {
			pieces = append(pieces, m)
		}
	}
	if len(pieces) == 0 {
		if t := res.text(); t != "" {
			return t
		}
		if f == nil {
			return name + ": orc.ai accepted the call and returned no result to read."
		}
		return name + ": orc.ai accepted the call."
	}
	out := strings.Join(pieces, " ")
	if f != nil {
		out = addNext(out, f)
	}
	return out
}

// moveLine names the task and where it moved: "task 7c4eacc0 (fix header row)
// moved active → complete". A task with no id but a project is named by
// project; a bare task with neither facts to name it says nothing here and the
// caller's summary or text carries the result.
func moveLine(f *taskFacts) string {
	what := ""
	switch {
	case f.ID != "" && f.Title != "":
		what = "task " + f.ID + " (“" + f.Title + "”)"
	case f.ID != "":
		what = "task " + f.ID
	case f.Project != "":
		what = "the task in project " + f.Project
	}
	if what == "" {
		return ""
	}
	if f.From != "" && f.To != "" {
		return what + " moved " + f.From + " → " + f.To + "."
	}
	ctx := ""
	if f.Agent != "" {
		ctx = ", agent " + f.Agent
	}
	return sentence(what + ctx + ".")
}

// addNext closes the sentence pair the person acts on: what orc.ai will do
// from here.
func addNext(out string, f *taskFacts) string {
	if s := strings.TrimSpace(f.Next); s != "" {
		return out + " Next: " + sentence(s)
	}
	return out
}

// sentence makes a fragment end like a sentence. Phrases the endpoint already
// punctuated are left exactly as written.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	switch s[len(s)-1] {
	case '.', '!', '?':
		return s
	}
	return s + "."
}
