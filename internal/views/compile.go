// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package views

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/dataflow"
	"github.com/sourcenetwork/immutable"
)

const (
	fingerprintManifestVersion uint64 = 1
	engineFormatVersion        uint64 = 1
	stateFormatVersion         uint64 = 1
	keyFormatVersion           uint64 = 1
)

const rootSourceID dataflow.SourceID = "root"

const (
	rootProjectNodeID dataflow.NodeID  = "root.project"
	rootBaseNodeID    dataflow.NodeID  = "root.base"
	rootBaseTraceID   dataflow.TraceID = "root.base"
)

// MigrationIdentity identifies one migration edge that can affect a source row.
type MigrationIdentity struct {
	SourceVersionID      string
	DestinationVersionID string
	TransformID          string
}

// Plan is a pure compiled view plan. Local collection short IDs are bound separately.
type Plan struct {
	Circuit      *dataflow.Circuit
	Roles        map[dataflow.SourceID]sourcePlan
	ByCollection map[uint32][]dataflow.SourceID
	Grouped      bool
	GroupFields  []groupField
	Fingerprint  string

	view client.CollectionVersion
}

type groupField struct {
	Name string
	Kind client.FieldKind
}

// affectedPath returns the output row keys affected by one transformed entry.
type affectedPath func(dataflow.Entry) [][]byte

type fieldAssignment struct {
	sourceIndex      int
	destinationIndex int
}

type sourcePlan struct {
	input    dataflow.SourceID
	project  func(core.Doc) core.Doc
	affected affectedPath
	baseID   dataflow.TraceID

	collectionID string
	source       client.CollectionVersion
	projection   []int
	output       []fieldAssignment
	aliases      map[string]string
	filter       immutable.Option[request.Filter]
	matcher      compiledFilter
}

// Compile turns stored collection versions into a root-only circuit without accessing local state.
func Compile(
	view client.CollectionVersion,
	sources map[string]client.CollectionVersion,
	migrations []MigrationIdentity,
) (*Plan, error) {
	if !view.Query.HasValue() {
		return nil, fmt.Errorf("compile view %q: missing query source", view.Name)
	}
	querySource := view.Query.Value()
	sourceName := querySource.Query.Name
	if sourceName == "" {
		return nil, fmt.Errorf("compile view %q: missing root source name", view.Name)
	}

	source, err := resolveRootSource(sourceName, sources)
	if err != nil {
		return nil, fmt.Errorf("compile view %q: %w", view.Name, err)
	}
	if source.CollectionID == "" {
		return nil, fmt.Errorf("compile view %q: source %q has no collection ID", view.Name, sourceName)
	}

	indexes := make(map[string]int, len(source.Fields))
	for index, field := range source.Fields {
		if _, exists := indexes[field.Name]; exists {
			return nil, fmt.Errorf("compile view %q: source %q has duplicate field %q", view.Name, source.Name, field.Name)
		}
		indexes[field.Name] = index
	}
	if docIDIndex, ok := indexes[request.DocIDFieldName]; !ok || docIDIndex != core.DocIDFieldIndex {
		return nil, fmt.Errorf(
			"compile view %q: source %q must have %q at position %d",
			view.Name,
			source.Name,
			request.DocIDFieldName,
			core.DocIDFieldIndex,
		)
	}

	selected := make(map[int]struct{})
	aliases := make(map[string]string)
	assignments := make([]fieldAssignment, 0, len(querySource.Query.Fields))
	viewIndexes := make(map[string][]int, len(view.Fields))
	for index, field := range view.Fields {
		viewIndexes[field.Name] = append(viewIndexes[field.Name], index)
	}

	for _, selection := range querySource.Query.Fields {
		field, ok := selection.(*request.Field)
		if !ok {
			return nil, fmt.Errorf("compile view %q: root-only compiler does not support selection %T", view.Name, selection)
		}
		sourceIndex, ok := indexes[field.Name]
		if !ok {
			return nil, fmt.Errorf("compile view %q: source %q has no field %q", view.Name, source.Name, field.Name)
		}
		if source.Fields[sourceIndex].Kind == nil || source.Fields[sourceIndex].Kind.IsObject() {
			return nil, fmt.Errorf("compile view %q: field %q is not scalar", view.Name, field.Name)
		}
		selected[sourceIndex] = struct{}{}

		outputName := field.Name
		if field.Alias.HasValue() {
			outputName = field.Alias.Value()
			if _, exists := aliases[outputName]; !exists {
				aliases[outputName] = field.Name
			}
		}
		for _, destinationIndex := range viewIndexes[outputName] {
			assignments = append(assignments, fieldAssignment{
				sourceIndex:      sourceIndex,
				destinationIndex: destinationIndex,
			})
		}
	}

	if querySource.Query.Filter.HasValue() {
		if err := collectFilterDependencies(
			querySource.Query.Filter.Value().Conditions,
			source,
			indexes,
			aliases,
			selected,
		); err != nil {
			return nil, fmt.Errorf("compile view %q: %w", view.Name, err)
		}
	}

	var matcher compiledFilter
	if querySource.Query.Filter.HasValue() {
		matcher = compileRequestFilter(querySource.Query.Filter.Value(), indexes, aliases)
	}

	projection := make([]int, 0, len(selected))
	for index := range selected {
		projection = append(projection, index)
	}
	sort.Ints(projection)
	project := makeProjection(len(source.Fields), projection)

	fingerprint, err := compileFingerprint(view, sources, migrations)
	if err != nil {
		return nil, fmt.Errorf("compile view %q fingerprint: %w", view.Name, err)
	}

	role := sourcePlan{
		input:        rootSourceID,
		project:      project,
		affected:     func(entry dataflow.Entry) [][]byte { return [][]byte{entry.DocID} },
		baseID:       rootBaseTraceID,
		collectionID: source.CollectionID,
		source:       source,
		projection:   projection,
		output:       assignments,
		aliases:      aliases,
		filter:       querySource.Query.Filter,
		matcher:      matcher,
	}
	transform := dataflow.Transform{Fn: func(entry dataflow.Entry) (dataflow.Entry, bool) {
		entry.Key = entry.DocID
		entry.Row = project(entry.Row)
		return entry, true
	}}

	return &Plan{
		Circuit: &dataflow.Circuit{
			Nodes: map[dataflow.NodeID]dataflow.Node{
				rootProjectNodeID: transform,
				rootBaseNodeID:    dataflow.Arrange{Trace: rootBaseTraceID},
			},
			Inputs: map[dataflow.SourceID][]dataflow.NodeID{
				rootSourceID: {rootProjectNodeID},
			},
			Edges: map[dataflow.NodeID][]dataflow.NodeID{
				rootProjectNodeID: {rootBaseNodeID},
			},
			Order: []dataflow.NodeID{rootProjectNodeID, rootBaseNodeID},
		},
		Roles: map[dataflow.SourceID]sourcePlan{
			rootSourceID: role,
		},
		ByCollection: make(map[uint32][]dataflow.SourceID),
		Fingerprint:  fingerprint,
		view:         view,
	}, nil
}

// BindSourceShortIDs atomically binds immutable collection IDs to local short IDs.
func (p *Plan) BindSourceShortIDs(shortIDs map[string]uint32) error {
	if p == nil {
		return fmt.Errorf("bind source short IDs: nil plan")
	}

	roleNames := make([]string, 0, len(p.Roles))
	for role := range p.Roles {
		roleNames = append(roleNames, string(role))
	}
	sort.Strings(roleNames)

	bound := make(map[uint32][]dataflow.SourceID)
	for _, roleName := range roleNames {
		roleID := dataflow.SourceID(roleName)
		role := p.Roles[roleID]
		shortID, ok := shortIDs[role.collectionID]
		if !ok {
			return fmt.Errorf("bind source short IDs: missing collection %q for role %q", role.collectionID, roleID)
		}
		if shortID == 0 {
			return fmt.Errorf("bind source short IDs: collection %q has zero short ID", role.collectionID)
		}
		bound[shortID] = append(bound[shortID], roleID)
	}
	p.ByCollection = bound
	return nil
}

func resolveRootSource(
	sourceName string,
	sources map[string]client.CollectionVersion,
) (client.CollectionVersion, error) {
	if source, ok := sources[sourceName]; ok {
		return source, nil
	}

	matchSet := make(map[string]client.CollectionVersion)
	for _, source := range sources {
		if source.Name != sourceName && source.CollectionID != sourceName && source.VersionID != sourceName {
			continue
		}
		encoded, err := marshalFingerprintCollection(source)
		if err != nil {
			return client.CollectionVersion{}, fmt.Errorf("encode root source candidate: %w", err)
		}
		matchSet[string(encoded)] = source
	}
	definitions := make([]string, 0, len(matchSet))
	for definition := range matchSet {
		definitions = append(definitions, definition)
	}
	sort.Strings(definitions)
	matches := make([]client.CollectionVersion, len(definitions))
	for index, definition := range definitions {
		matches[index] = matchSet[definition]
	}
	if len(matches) == 0 {
		return client.CollectionVersion{}, fmt.Errorf("root source %q was not supplied", sourceName)
	}
	if len(matches) == 1 {
		return matches[0], nil
	}

	var active *client.CollectionVersion
	for index := range matches {
		if !matches[index].IsActive {
			continue
		}
		if active != nil {
			return client.CollectionVersion{}, fmt.Errorf("root source %q is ambiguous", sourceName)
		}
		active = &matches[index]
	}
	if active == nil {
		return client.CollectionVersion{}, fmt.Errorf("root source %q is ambiguous", sourceName)
	}
	return *active, nil
}

func collectFilterDependencies(
	value any,
	source client.CollectionVersion,
	indexes map[string]int,
	aliases map[string]string,
	dependencies map[int]struct{},
) error {
	switch typed := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			fieldName := key
			fieldIndex, isField := indexes[fieldName]
			if !isField {
				if aliasName, isAlias := aliases[key]; isAlias {
					fieldName = aliasName
					fieldIndex, isField = indexes[fieldName]
				}
			}
			if isField {
				field := source.Fields[fieldIndex]
				if field.Kind == nil || field.Kind.IsObject() {
					return fmt.Errorf("filter field %q is not scalar", fieldName)
				}
				dependencies[fieldIndex] = struct{}{}
				continue
			}

			switch key {
			case request.FilterOpAnd, request.FilterOpOr, request.FilterOpNot, request.AliasFieldName:
				if err := collectFilterDependencies(typed[key], source, indexes, aliases, dependencies); err != nil {
					return err
				}
			default:
				if !strings.HasPrefix(key, "_") {
					if err := collectFilterDependencies(typed[key], source, indexes, aliases, dependencies); err != nil {
						return err
					}
				}
			}
		}
	case []any:
		for _, child := range typed {
			if err := collectFilterDependencies(child, source, indexes, aliases, dependencies); err != nil {
				return err
			}
		}
	}
	return nil
}

func makeProjection(fieldCount int, positions []int) func(core.Doc) core.Doc {
	allFields := len(positions) == fieldCount
	return func(document core.Doc) core.Doc {
		if allFields && len(document.Fields) == fieldCount {
			return document
		}
		projected := document
		projected.Fields = make(core.DocFields, fieldCount)
		for _, position := range positions {
			if position < len(document.Fields) {
				projected.Fields[position] = document.Fields[position]
			}
		}
		return projected
	}
}

func compileFingerprint(
	view client.CollectionVersion,
	sources map[string]client.CollectionVersion,
	migrations []MigrationIdentity,
) (string, error) {
	viewBytes, err := marshalFingerprintCollection(view)
	if err != nil {
		return "", fmt.Errorf("encode view: %w", err)
	}

	sourceSet := make(map[string][]byte, len(sources))
	for _, source := range sources {
		encoded, err := marshalFingerprintCollection(source)
		if err != nil {
			return "", fmt.Errorf("encode source %q: %w", source.VersionID, err)
		}
		sourceSet[string(encoded)] = encoded
	}
	sourceBytes := make([][]byte, 0, len(sourceSet))
	for _, encoded := range sourceSet {
		sourceBytes = append(sourceBytes, encoded)
	}
	sort.Slice(sourceBytes, func(i, j int) bool { return bytes.Compare(sourceBytes[i], sourceBytes[j]) < 0 })

	sortedMigrations := append([]MigrationIdentity(nil), migrations...)
	sort.Slice(sortedMigrations, func(i, j int) bool {
		left, right := sortedMigrations[i], sortedMigrations[j]
		if left.SourceVersionID != right.SourceVersionID {
			return left.SourceVersionID < right.SourceVersionID
		}
		if left.DestinationVersionID != right.DestinationVersionID {
			return left.DestinationVersionID < right.DestinationVersionID
		}
		return left.TransformID < right.TransformID
	})
	migrationManifest := make([][]string, len(sortedMigrations))
	for index, migration := range sortedMigrations {
		migrationManifest[index] = []string{
			migration.SourceVersionID,
			migration.DestinationVersionID,
			migration.TransformID,
		}
	}

	encoder, err := client.CborEncodingOptions().EncMode()
	if err != nil {
		return "", fmt.Errorf("create canonical encoder: %w", err)
	}
	manifest, err := encoder.Marshal([]any{
		fingerprintManifestVersion,
		engineFormatVersion,
		stateFormatVersion,
		keyFormatVersion,
		uint64(codecVersion),
		viewBytes,
		sourceBytes,
		migrationManifest,
	})
	if err != nil {
		return "", fmt.Errorf("encode canonical manifest: %w", err)
	}
	hash := sha256.Sum256(manifest)
	return hex.EncodeToString(hash[:]), nil
}

func marshalFingerprintCollection(collection client.CollectionVersion) ([]byte, error) {
	collection.Indexes = nil
	collection.EncryptedIndexes = nil
	return json.Marshal(collection)
}
