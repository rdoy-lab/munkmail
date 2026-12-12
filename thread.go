package main

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	gomail "github.com/emersion/go-message/mail"
)

func messageReferences(h gomail.Header) []string {
	refs, _ := h.MsgIDList("References")
	parents, _ := h.MsgIDList("In-Reply-To")
	if len(parents) == 1 && !slices.Contains(refs, parents[0]) {
		refs = append(refs, parents[0])
	}
	return refs
}

// The hidden compose fields are untrusted. Require one bare message ID per field.
func replyReferences(ids []string) []string {
	for _, id := range ids {
		if strings.ContainsAny(id, "\r\n<>") {
			return nil
		}
		var h gomail.Header
		h.SetMessageID(id)
		if parsed, err := h.MessageID(); err != nil || parsed != id {
			return nil
		}
	}
	return ids
}

type threadRow struct {
	Body                        string
	BodyIsHTML, Partial         bool
	Folder, From, Subject, Date string
	UID                         imap.UID
	Current                     bool
	Depth                       int
	id                          string
	refs                        []string
	when                        time.Time
}

// Search for the root and messages referencing it.
func threadSearch(id string) imap.SearchCriteria {
	field := func(key string) imap.SearchCriteria {
		return imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: key, Value: "<" + id + ">"}}}
	}
	replies := imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{field("References"), field("In-Reply-To")}}}
	return imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{field("Message-ID"), replies}}}
}

// fetchRawMessage has already selected folder. Thread lookup is best-effort:
// a failed search must not prevent reading the selected message.
func messageThread(c *imapclient.Client, folder string, current *imapclient.FetchMessageBuffer, pm *ParsedMessage) []threadRow {
	if len(pm.References) == 0 {
		return nil
	}
	criteria := threadSearch(pm.References[0])
	criteria.NotFlag = []imap.Flag{imap.FlagDeleted}
	folders := []string{folder}
	if !strings.EqualFold(folder, "INBOX") {
		folders = append(folders, "INBOX")
	}
	sent := findSpecialFolder(c, imap.MailboxAttrSent, "Sent", "Sent Items", "Sent Messages")
	if sent != "" && !slices.Contains(folders, sent) {
		folders = append(folders, sent)
	}
	open := threadRow{Folder: folder, UID: current.UID, Current: true, Subject: pm.Subject, Body: pm.Body, BodyIsHTML: pm.BodyIsHTML,
		From: pm.From, Date: pm.Date, id: pm.MessageID, refs: pm.References}
	if current.Envelope != nil {
		open.when = current.Envelope.Date
		open.From = formatAddrList(current.Envelope.From)
	}
	rows := []threadRow{open}
	for _, name := range folders {
		if name != folder {
			if _, err := c.Select(name, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
				continue
			}
		}
		result, err := c.UIDSearch(&criteria, nil).Wait()
		if err != nil {
			continue
		}
		uids := result.AllUIDs()
		if name == folder {
			uids = slices.DeleteFunc(uids, func(id imap.UID) bool { return id == current.UID })
		}
		if len(uids) == 0 {
			continue
		}
		// Bound each peek so a large attachment isn't downloaded in full.
		section := &imap.FetchItemBodySection{Peek: true, Partial: &imap.SectionPartial{Size: 256 << 10}}
		bufs, err := c.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{UID: true, Envelope: true, RFC822Size: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
		if err != nil {
			continue
		}
		for _, b := range bufs {
			env := b.Envelope
			if env == nil {
				continue
			}
			row := threadRow{Folder: name, UID: b.UID,
				id: env.MessageID, refs: env.InReplyTo, when: env.Date, From: formatAddrList(env.From), Subject: env.Subject}
			raw := b.FindBodySection(section)
			msg, err := parseMessage(raw)
			row.Partial = err != nil || int64(len(raw)) < b.RFC822Size
			if err == nil {
				row.refs, row.Body, row.BodyIsHTML = msg.References, msg.Body, msg.BodyIsHTML
			}
			if row.Subject == "" {
				row.Subject = "(no subject)"
			}
			rows = append(rows, row)
		}
	}
	return orderThread(rows)
}

func orderThread(rows []threadRow) []threadRow {
	selected := slices.IndexFunc(rows, func(r threadRow) bool { return r.Current })
	if selected < 0 {
		return nil
	}
	open := rows[selected]
	byID := make(map[string]*threadRow)
	for i := range rows {
		r := &rows[i]
		if r.id != "" && byID[r.id] == nil {
			byID[r.id] = r
		}
	}
	// Attach to the nearest available ancestor, skipping missing messages.
	children := make(map[*threadRow][]*threadRow)
	for i := range rows {
		r := &rows[i]
		if r.id != "" && byID[r.id] != r {
			continue
		}
		var parent *threadRow
		for _, id := range r.refs {
			if p := byID[id]; p != nil && p != r {
				parent = p
			}
		}
		children[parent] = append(children[parent], r)
	}
	var ordered []threadRow
	var visit func(*threadRow, int)
	visit = func(parent *threadRow, depth int) {
		for _, r := range children[parent] {
			if !r.when.IsZero() {
				r.Date = r.when.Format("Jan 2, 2006 3:04 pm")
			}
			// Never descend into replies to the selected message, even if
			// their dates are missing or the sender's clock is wrong.
			if !r.Current {
				visit(r, depth+1)
				if !open.when.IsZero() && r.when.After(open.when) {
					continue
				}
				r.Depth = min(depth, 12)
			}
			ordered = append(ordered, *r)
		}
	}
	visit(nil, 0)
	if len(ordered) < 2 || !slices.ContainsFunc(ordered, func(r threadRow) bool { return r.Current }) {
		return nil
	}
	// Pin the selected message first and the original last. Visiting replies
	// before parents above preserves that order for equal or missing dates.
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.Current != b.Current {
			return a.Current
		}
		if (len(a.refs) == 0) != (len(b.refs) == 0) {
			return len(a.refs) != 0
		}
		return a.when.After(b.when)
	})
	return ordered
}
