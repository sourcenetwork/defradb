// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package dataflow

import (
	"fmt"
	"sort"

	"github.com/sourcenetwork/defradb/internal/core"
)

// Sign marks an entry as an addition or a removal.
type Sign int8

const (
	Add    Sign = 1
	Remove Sign = -1
)

// Entry is one row change at one point in a circuit.
type Entry struct {
	Key        []byte
	DocID      []byte
	DocShortID uint64
	Row        core.Doc
	Sign       Sign
}

// Delta is a consolidated set of row changes.
type Delta struct {
	Entries []Entry
}

func (d Delta) validate() error {
	for index, entry := range d.Entries {
		if entry.Sign != Add && entry.Sign != Remove {
			return fmt.Errorf("entry %d has invalid sign %d", index, entry.Sign)
		}
	}
	return nil
}

// Consolidate returns a deterministically ordered delta containing at most one
// removal and one addition for each (key, document short ID) pair.
func (d Delta) Consolidate() Delta {
	if len(d.Entries) < 2 {
		return d
	}
	type identity struct {
		key        string
		docShortID uint64
	}
	type changes struct {
		remove    Entry
		add       Entry
		hasRemove bool
		hasAdd    bool
	}

	byIdentity := make(map[identity]changes, len(d.Entries))
	for _, entry := range d.Entries {
		id := identity{key: string(entry.Key), docShortID: entry.DocShortID}
		change := byIdentity[id]
		switch entry.Sign {
		case Remove:
			change.remove = entry
			change.hasRemove = true
		case Add:
			change.add = entry
			change.hasAdd = true
		}
		byIdentity[id] = change
	}
	identities := make([]identity, 0, len(byIdentity))
	for id := range byIdentity {
		identities = append(identities, id)
	}
	sort.Slice(identities, func(i, j int) bool {
		if identities[i].key != identities[j].key {
			return identities[i].key < identities[j].key
		}
		return identities[i].docShortID < identities[j].docShortID
	})

	entries := make([]Entry, 0, len(d.Entries))
	for _, id := range identities {
		change := byIdentity[id]
		if change.hasRemove {
			entries = append(entries, change.remove)
		}
		if change.hasAdd {
			entries = append(entries, change.add)
		}
	}
	return Delta{Entries: entries}
}
