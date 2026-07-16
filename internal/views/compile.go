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
	engineFormatVersion        uint64 = 2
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

	edges               map[relationEdgeID]relationEdge
	rules               map[affectedRuleID]affectedRule
	sourceCollectionIDs []string
	view                client.CollectionVersion
}

type groupField struct {
	Name string
	Kind client.FieldKind
}

type relationEdgeID string

type affectedRuleID uint32

type affectedHopMode uint8

const (
	affectedHopDirectFK affectedHopMode = iota + 1
	affectedHopReverseScan
)

type relationEdge struct {
	id                 relationEdgeID
	parent             dataflow.SourceID
	child              dataflow.SourceID
	many               bool
	hidden             bool
	responseName       string
	evalIndex          int
	destinationIndexes []int
	fkRole             dataflow.SourceID
	fkIndex            int
	arrangementID      dataflow.TraceID
}

type affectedHop struct {
	edge          relationEdgeID
	parent        dataflow.SourceID
	mode          affectedHopMode
	fkIndex       int
	arrangementID dataflow.TraceID
}

type affectedRule struct {
	id     affectedRuleID
	source dataflow.SourceID
	hops   []affectedHop
}

type fieldAssignment struct {
	sourceIndex      int
	destinationIndex int
}

type filterBinding struct {
	index int
	child *filterScope
}

type filterScope struct {
	fields  map[string]filterBinding
	aliases map[string]filterBinding
}

type sourcePlan struct {
	input   dataflow.SourceID
	project func(core.Doc) core.Doc
	baseID  dataflow.TraceID

	collectionID string
	source       client.CollectionVersion
	projection   []int
	output       []fieldAssignment
	aliases      map[string]string
	filter       immutable.Option[request.Filter]
	matcher      compiledFilter

	children     []relationEdgeID
	evalWidth    int
	filterScope  *filterScope
	outputSchema client.CollectionVersion
}

// Compile turns stored collection versions into an occurrence-role relation circuit without local state.
func Compile(
	view client.CollectionVersion,
	sources map[string]client.CollectionVersion,
	migrations []MigrationIdentity,
) (*Plan, error) {
	if !view.Query.HasValue() {
		return nil, fmt.Errorf("compile view %q: missing query source", view.Name)
	}
	query := view.Query.Value().Query
	if query.Name == "" {
		return nil, fmt.Errorf("compile view %q: missing root source name", view.Name)
	}
	if query.GroupBy.HasValue() {
		return nil, fmt.Errorf("compile view %q: groupBy remains unsupported", view.Name)
	}
	root, err := resolveRootSource(query.Name, sources)
	if err != nil {
		return nil, fmt.Errorf("compile view %q: %w", view.Name, err)
	}
	if root.CollectionID == "" {
		return nil, fmt.Errorf("compile view %q: source %q has no collection ID", view.Name, query.Name)
	}

	compiler := relationCompiler{
		view:       view,
		sources:    canonicalDefinitions(sources),
		roles:      make(map[dataflow.SourceID]sourcePlan),
		edges:      make(map[relationEdgeID]relationEdge),
		parentEdge: make(map[dataflow.SourceID]relationEdgeID),
		selected:   make(map[dataflow.SourceID]map[int]struct{}),
	}
	if err := compiler.compileRole(rootSourceID, root, view, &query, false); err != nil {
		return nil, fmt.Errorf("compile view %q: %w", view.Name, err)
	}
	compiler.finishRoles()
	rules := compiler.compileRules()
	circuit := compiler.compileCircuit()
	collectionIDs := compiler.sourceCollectionIDs()
	fingerprint, err := compileFingerprint(view, sources, migrations, collectionIDs, compiler.outputCollectionIDs())
	if err != nil {
		return nil, fmt.Errorf("compile view %q fingerprint: %w", view.Name, err)
	}

	return &Plan{
		Circuit:             circuit,
		Roles:               compiler.roles,
		ByCollection:        make(map[uint32][]dataflow.SourceID),
		Fingerprint:         fingerprint,
		edges:               compiler.edges,
		rules:               rules,
		sourceCollectionIDs: collectionIDs,
		view:                view,
	}, nil
}

type relationCompiler struct {
	view       client.CollectionVersion
	sources    []client.CollectionVersion
	roles      map[dataflow.SourceID]sourcePlan
	edges      map[relationEdgeID]relationEdge
	parentEdge map[dataflow.SourceID]relationEdgeID
	selected   map[dataflow.SourceID]map[int]struct{}
}

func canonicalDefinitions(sources map[string]client.CollectionVersion) []client.CollectionVersion {
	unique := make(map[string]client.CollectionVersion, len(sources))
	for _, source := range sources {
		key := source.VersionID
		if key == "" {
			key = source.CollectionID + "\x00" + source.Name
		}
		unique[key] = source
	}
	definitions := make([]client.CollectionVersion, 0, len(unique))
	for _, source := range unique {
		definitions = append(definitions, source)
	}
	sort.Slice(definitions, func(i, j int) bool {
		if definitions[i].CollectionID != definitions[j].CollectionID {
			return definitions[i].CollectionID < definitions[j].CollectionID
		}
		if definitions[i].VersionID != definitions[j].VersionID {
			return definitions[i].VersionID < definitions[j].VersionID
		}
		return definitions[i].Name < definitions[j].Name
	})
	return definitions
}

func (c *relationCompiler) compileRole(
	roleID dataflow.SourceID,
	source client.CollectionVersion,
	outputSchema client.CollectionVersion,
	selection *request.Select,
	hidden bool,
) error {
	indexes, err := sourceFieldIndexes(source)
	if err != nil {
		return err
	}
	role := sourcePlan{
		input:        roleID,
		baseID:       dataflow.TraceID(string(roleID) + ".base"),
		collectionID: source.CollectionID,
		source:       source,
		aliases:      make(map[string]string),
		evalWidth:    len(source.Fields),
		filterScope: &filterScope{
			fields:  make(map[string]filterBinding),
			aliases: make(map[string]filterBinding),
		},
		outputSchema: outputSchema,
	}
	for name, index := range indexes {
		field := source.Fields[index]
		if field.Kind != nil && !field.Kind.IsObject() {
			role.filterScope.fields[name] = filterBinding{index: index}
		}
	}
	c.roles[roleID] = role
	c.selected[roleID] = make(map[int]struct{})
	if selection == nil {
		return nil
	}
	if selection.GroupBy.HasValue() {
		return fmt.Errorf("role %q: groupBy remains unsupported", roleID)
	}
	for ordinal, item := range selection.Fields {
		switch typed := item.(type) {
		case *request.Field:
			if typed == nil {
				return fmt.Errorf("role %q: nil field selection", roleID)
			}
			if err := c.compileScalarSelection(roleID, *typed, indexes); err != nil {
				return err
			}
		case request.Field:
			if err := c.compileScalarSelection(roleID, typed, indexes); err != nil {
				return err
			}
		case *request.Select:
			if typed == nil {
				return fmt.Errorf("role %q: nil relation selection", roleID)
			}
			if err := c.compileSelectedRelation(roleID, ordinal, typed, indexes); err != nil {
				return err
			}
		case request.Select:
			child := typed
			if err := c.compileSelectedRelation(roleID, ordinal, &child, indexes); err != nil {
				return err
			}
		case *request.Aggregate, request.Aggregate:
			return fmt.Errorf("role %q: aggregates remain unsupported", roleID)
		default:
			return fmt.Errorf("role %q: unsupported selection %T", roleID, item)
		}
	}
	role = c.roles[roleID]
	role.filter = selection.Filter
	if selection.Filter.HasValue() {
		if err := c.collectRelationFilter(roleID, selection.Filter.Value().Conditions, indexes); err != nil {
			return err
		}
		role = c.roles[roleID]
		role.matcher = compileScopedRequestFilter(selection.Filter.Value(), role.filterScope)
		c.roles[roleID] = role
	}
	return nil
}

func sourceFieldIndexes(source client.CollectionVersion) (map[string]int, error) {
	indexes := make(map[string]int, len(source.Fields))
	for index, field := range source.Fields {
		if _, exists := indexes[field.Name]; exists {
			return nil, fmt.Errorf("source %q has duplicate field %q", source.Name, field.Name)
		}
		indexes[field.Name] = index
	}
	if docIDIndex, ok := indexes[request.DocIDFieldName]; !ok || docIDIndex != core.DocIDFieldIndex {
		return nil, fmt.Errorf(
			"source %q must have %q at position %d",
			source.Name,
			request.DocIDFieldName,
			core.DocIDFieldIndex,
		)
	}
	return indexes, nil
}

func (c *relationCompiler) compileScalarSelection(
	roleID dataflow.SourceID,
	field request.Field,
	indexes map[string]int,
) error {
	role := c.roles[roleID]
	sourceIndex, ok := indexes[field.Name]
	if !ok {
		return fmt.Errorf("source %q has no field %q", role.source.Name, field.Name)
	}
	if role.source.Fields[sourceIndex].Kind == nil || role.source.Fields[sourceIndex].Kind.IsObject() {
		return fmt.Errorf("field %q on source %q is not scalar", field.Name, role.source.Name)
	}
	c.selected[roleID][sourceIndex] = struct{}{}
	outputName := field.Name
	if field.Alias.HasValue() {
		outputName = field.Alias.Value()
		if _, exists := role.aliases[outputName]; !exists {
			role.aliases[outputName] = field.Name
		}
		role.filterScope.aliases[outputName] = filterBinding{index: sourceIndex}
	}
	for index, destination := range role.outputSchema.Fields {
		if destination.Name == outputName {
			role.output = append(role.output, fieldAssignment{sourceIndex: sourceIndex, destinationIndex: index})
		}
	}
	c.roles[roleID] = role
	return nil
}

func (c *relationCompiler) compileSelectedRelation(
	parentID dataflow.SourceID,
	ordinal int,
	selection *request.Select,
	indexes map[string]int,
) error {
	parent := c.roles[parentID]
	fieldIndex, ok := indexes[selection.Name]
	if !ok {
		return fmt.Errorf("source %q has no field %q", parent.source.Name, selection.Name)
	}
	field := parent.source.Fields[fieldIndex]
	if field.Kind == nil || !field.Kind.IsObject() {
		return fmt.Errorf("field %q on source %q is not a relation", selection.Name, parent.source.Name)
	}
	childID := selectedRoleID(parentID, ordinal, selection.Name)
	responseName := selection.Name
	if selection.Alias.HasValue() {
		responseName = selection.Alias.Value()
		if _, exists := parent.aliases[responseName]; !exists {
			parent.aliases[responseName] = selection.Name
		}
		c.roles[parentID] = parent
	}
	return c.addRelation(parentID, childID, field, selection, false, responseName)
}

func selectedRoleID(parent dataflow.SourceID, ordinal int, fieldName string) dataflow.SourceID {
	return dataflow.SourceID(fmt.Sprintf("%s/s%d:%d:%s", parent, ordinal, len(fieldName), fieldName))
}

func hiddenRoleID(parent dataflow.SourceID, fieldName string) dataflow.SourceID {
	return dataflow.SourceID(fmt.Sprintf("%s/f%d:%s", parent, len(fieldName), fieldName))
}

func (c *relationCompiler) addRelation(
	parentID dataflow.SourceID,
	childID dataflow.SourceID,
	field client.CollectionFieldDescription,
	selection *request.Select,
	hidden bool,
	responseName string,
) error {
	parent := c.roles[parentID]
	childSource, inverse, fkRole, fkIndex, err := c.resolveRelation(parentID, parent.source, field, childID)
	if err != nil {
		return err
	}
	childOutput := client.CollectionVersion{}
	destinationIndexes := make([]int, 0, 1)
	if !hidden {
		for index, destination := range parent.outputSchema.Fields {
			if destination.Name != responseName {
				continue
			}
			destinationIndexes = append(destinationIndexes, index)
			if childOutput.CollectionID == "" && destination.Kind != nil && destination.Kind.IsObject() {
				if resolved, ok := c.resolveTarget(parent.outputSchema, destination.Kind); ok {
					childOutput = resolved
				}
			}
		}
	}
	if _, exists := c.roles[childID]; exists {
		return fmt.Errorf("relation role %q is duplicated", childID)
	}
	if err := c.compileRole(childID, childSource, childOutput, selection, hidden); err != nil {
		return err
	}
	edgeID := relationEdgeID("e:" + string(childID))
	evalIndex := -1
	if hidden {
		parent = c.roles[parentID]
		evalIndex = parent.evalWidth
		parent.evalWidth++
	}
	edge := relationEdge{
		id:                 edgeID,
		parent:             parentID,
		child:              childID,
		many:               field.Kind.IsArray(),
		hidden:             hidden,
		responseName:       responseName,
		evalIndex:          evalIndex,
		destinationIndexes: destinationIndexes,
		fkRole:             fkRole,
		fkIndex:            fkIndex,
		arrangementID:      dataflow.TraceID(string(edgeID) + ".fk"),
	}
	_ = inverse
	c.edges[edgeID] = edge
	c.parentEdge[childID] = edgeID
	parent.children = append(parent.children, edgeID)
	c.roles[parentID] = parent
	return nil
}

func (c *relationCompiler) resolveRelation(
	parentID dataflow.SourceID,
	parent client.CollectionVersion,
	field client.CollectionFieldDescription,
	childID dataflow.SourceID,
) (client.CollectionVersion, client.CollectionFieldDescription, dataflow.SourceID, int, error) {
	child, ok := c.resolveTarget(parent, field.Kind)
	if !ok {
		return client.CollectionVersion{}, client.CollectionFieldDescription{}, "", 0,
			fmt.Errorf("relation %q on %q has no active target", field.Name, parent.Name)
	}
	relationName := field.RelationName.Value()
	if relationName == "" {
		return client.CollectionVersion{}, client.CollectionFieldDescription{}, "", 0,
			fmt.Errorf("relation %q on %q has no relation name", field.Name, parent.Name)
	}
	inverses := make([]client.CollectionFieldDescription, 0, 1)
	for _, candidate := range child.Fields {
		if candidate.Kind == nil || !candidate.Kind.IsObject() || candidate.RelationName.Value() != relationName {
			continue
		}
		if parent.CollectionID == child.CollectionID && candidate.Name == field.Name {
			continue
		}
		back, resolves := c.resolveTarget(child, candidate.Kind)
		if !resolves || back.CollectionID != parent.CollectionID {
			continue
		}
		inverses = append(inverses, candidate)
	}
	if len(inverses) > 1 {
		return client.CollectionVersion{}, client.CollectionFieldDescription{}, "", 0,
			fmt.Errorf("relation %q on %q has ambiguous inverse metadata", field.Name, parent.Name)
	}
	var inverse client.CollectionFieldDescription
	if len(inverses) == 1 {
		inverse = inverses[0]
	}
	parentPrimary := field.IsPrimary
	childPrimary := len(inverses) == 1 && inverse.IsPrimary
	if parentPrimary == childPrimary {
		return client.CollectionVersion{}, client.CollectionFieldDescription{}, "", 0,
			fmt.Errorf("relation %q on %q must have exactly one primary carrier", field.Name, parent.Name)
	}
	carrierRole, carrierSource, carrierField := parentID, parent, field
	if childPrimary {
		carrierRole, carrierSource, carrierField = childID, child, inverse
	}
	if carrierField.Kind.IsArray() {
		return client.CollectionVersion{}, client.CollectionFieldDescription{}, "", 0,
			fmt.Errorf("relation %q primary carrier is an array", carrierField.Name)
	}
	fkName := request.ToFieldID(carrierField.Name)
	fk, ok := carrierSource.GetFieldByName(fkName)
	if !ok || fk.Kind != client.FieldKind_DocID {
		return client.CollectionVersion{}, client.CollectionFieldDescription{}, "", 0,
			fmt.Errorf("relation %q primary carrier has no DocID field %q", carrierField.Name, fkName)
	}
	fkIndex := 0
	for index := range carrierSource.Fields {
		if carrierSource.Fields[index].Name == fkName {
			fkIndex = index
			break
		}
	}
	return child, inverse, carrierRole, fkIndex, nil
}

func (c *relationCompiler) resolveTarget(
	host client.CollectionVersion,
	kind client.FieldKind,
) (client.CollectionVersion, bool) {
	switch typed := kind.(type) {
	case *client.CollectionKind:
		if host.CollectionID != "" && (host.CollectionID == typed.CollectionID || host.VersionID == typed.CollectionID) {
			return host, true
		}
	case *client.NamedKind:
		if host.Name != "" && host.Name == typed.Name {
			return host, true
		}
	case *client.SelfKind:
		if typed.RelativeID == "" {
			return host, true
		}
	}
	matches := make([]client.CollectionVersion, 0, 1)
	for _, source := range c.sources {
		match := false
		switch typed := kind.(type) {
		case *client.CollectionKind:
			match = source.CollectionID == typed.CollectionID || source.VersionID == typed.CollectionID
		case *client.NamedKind:
			match = source.Name == typed.Name
		case *client.SelfKind:
			if typed.RelativeID == "" {
				match = source.CollectionID == host.CollectionID && source.IsActive
			} else if host.CollectionSet.HasValue() && source.CollectionSet.HasValue() {
				hostSet, sourceSet := host.CollectionSet.Value(), source.CollectionSet.Value()
				match = hostSet.CollectionSetID == sourceSet.CollectionSetID &&
					fmt.Sprint(sourceSet.RelativeID) == typed.RelativeID
			}
		}
		if match {
			matches = append(matches, source)
		}
	}
	if len(matches) == 0 {
		return client.CollectionVersion{}, false
	}
	for _, match := range matches {
		if match.IsActive {
			return match, true
		}
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	return client.CollectionVersion{}, false
}

func (c *relationCompiler) collectRelationFilter(
	roleID dataflow.SourceID,
	value any,
	indexes map[string]int,
) error {
	switch typed := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			role := c.roles[roleID]
			fieldName := key
			fieldIndex, isField := indexes[fieldName]
			if !isField {
				if alias, ok := role.aliases[key]; ok {
					fieldName = alias
					fieldIndex, isField = indexes[fieldName]
				}
			}
			if isField {
				field := role.source.Fields[fieldIndex]
				if field.Kind == nil {
					return fmt.Errorf("filter field %q has no kind", fieldName)
				}
				if !field.Kind.IsObject() {
					c.selected[roleID][fieldIndex] = struct{}{}
					continue
				}
				childID := hiddenRoleID(roleID, fieldName)
				if _, exists := c.roles[childID]; !exists {
					if err := c.addRelation(roleID, childID, field, nil, true, fieldName); err != nil {
						return err
					}
				}
				role = c.roles[roleID]
				edge := c.edges[relationEdgeID("e:"+string(childID))]
				child := c.roles[childID]
				binding := filterBinding{index: edge.evalIndex, child: child.filterScope}
				role.filterScope.fields[fieldName] = binding
				if key != fieldName {
					role.filterScope.aliases[key] = binding
				}
				c.roles[roleID] = role
				childIndexes, err := sourceFieldIndexes(child.source)
				if err != nil {
					return err
				}
				if err := c.collectRelationFilter(childID, typed[key], childIndexes); err != nil {
					return err
				}
				continue
			}
			switch key {
			case request.FilterOpAnd, request.FilterOpOr, request.FilterOpNot, request.AliasFieldName:
				if err := c.collectRelationFilter(roleID, typed[key], indexes); err != nil {
					return err
				}
			default:
				if !strings.HasPrefix(key, "_") {
					if err := c.collectRelationFilter(roleID, typed[key], indexes); err != nil {
						return err
					}
				}
			}
		}
	case []any:
		for _, child := range typed {
			if err := c.collectRelationFilter(roleID, child, indexes); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *relationCompiler) finishRoles() {
	for _, edge := range c.edges {
		c.selected[edge.fkRole][edge.fkIndex] = struct{}{}
	}
	for roleID, role := range c.roles {
		projection := make([]int, 0, len(c.selected[roleID]))
		for index := range c.selected[roleID] {
			projection = append(projection, index)
		}
		sort.Ints(projection)
		sort.Slice(role.children, func(i, j int) bool { return role.children[i] < role.children[j] })
		role.projection = projection
		role.project = makeProjection(len(role.source.Fields), projection)
		c.roles[roleID] = role
	}
}

func (c *relationCompiler) compileRules() map[affectedRuleID]affectedRule {
	roleIDs := c.sortedRoleIDs()
	rules := make(map[affectedRuleID]affectedRule, len(roleIDs))
	for index, source := range roleIDs {
		hops := make([]affectedHop, 0)
		current := source
		for current != rootSourceID {
			edge := c.edges[c.parentEdge[current]]
			hop := affectedHop{edge: edge.id, parent: edge.parent, arrangementID: edge.arrangementID}
			if edge.fkRole == current {
				hop.mode = affectedHopDirectFK
				hop.fkIndex = edge.fkIndex
			} else {
				hop.mode = affectedHopReverseScan
				hop.fkIndex = -1
			}
			hops = append(hops, hop)
			current = edge.parent
		}
		id := affectedRuleID(index + 1)
		rules[id] = affectedRule{id: id, source: source, hops: hops}
	}
	return rules
}

func (c *relationCompiler) compileCircuit() *dataflow.Circuit {
	circuit := &dataflow.Circuit{
		Nodes:  make(map[dataflow.NodeID]dataflow.Node),
		Inputs: make(map[dataflow.SourceID][]dataflow.NodeID),
		Edges:  make(map[dataflow.NodeID][]dataflow.NodeID),
	}
	carrierEdges := make(map[dataflow.SourceID][]relationEdge)
	for _, edge := range c.edges {
		carrierEdges[edge.fkRole] = append(carrierEdges[edge.fkRole], edge)
	}
	for roleID := range carrierEdges {
		sort.Slice(carrierEdges[roleID], func(i, j int) bool {
			return carrierEdges[roleID][i].id < carrierEdges[roleID][j].id
		})
	}
	for _, roleID := range c.sortedRoleIDs() {
		role := c.roles[roleID]
		projectID := dataflow.NodeID(string(roleID) + ".project")
		baseID := dataflow.NodeID(string(roleID) + ".base")
		project := role.project
		circuit.Nodes[projectID] = dataflow.Transform{Fn: func(entry dataflow.Entry) (dataflow.Entry, bool) {
			entry.Key = entry.DocID
			entry.Row = project(entry.Row)
			return entry, true
		}}
		circuit.Nodes[baseID] = dataflow.Arrange{Trace: role.baseID}
		circuit.Inputs[roleID] = []dataflow.NodeID{projectID}
		circuit.Edges[projectID] = []dataflow.NodeID{baseID}
		circuit.Order = append(circuit.Order, projectID, baseID)
		for _, edge := range carrierEdges[roleID] {
			keyID := dataflow.NodeID(string(edge.id) + ".key")
			arrangeID := dataflow.NodeID(string(edge.id) + ".arrange")
			fkIndex := edge.fkIndex
			circuit.Nodes[keyID] = dataflow.Transform{Fn: func(entry dataflow.Entry) (dataflow.Entry, bool) {
				if fkIndex < 0 || fkIndex >= len(entry.Row.Fields) || entry.Row.Fields[fkIndex] == nil {
					return dataflow.Entry{}, false
				}
				switch value := entry.Row.Fields[fkIndex].(type) {
				case string:
					if value == "" {
						return dataflow.Entry{}, false
					}
					entry.Key = []byte(value)
				case []byte:
					if len(value) == 0 {
						return dataflow.Entry{}, false
					}
					entry.Key = bytes.Clone(value)
				default:
					return dataflow.Entry{}, false
				}
				return entry, true
			}}
			circuit.Nodes[arrangeID] = dataflow.Arrange{Trace: edge.arrangementID}
			circuit.Edges[projectID] = append(circuit.Edges[projectID], keyID)
			circuit.Edges[keyID] = []dataflow.NodeID{arrangeID}
			circuit.Order = append(circuit.Order, keyID, arrangeID)
		}
	}
	return circuit
}

func (c *relationCompiler) sortedRoleIDs() []dataflow.SourceID {
	values := make([]string, 0, len(c.roles))
	for roleID := range c.roles {
		values = append(values, string(roleID))
	}
	sort.Strings(values)
	result := make([]dataflow.SourceID, len(values))
	for index, value := range values {
		result[index] = dataflow.SourceID(value)
	}
	return result
}

func (c *relationCompiler) sourceCollectionIDs() []string {
	set := make(map[string]struct{})
	for _, role := range c.roles {
		set[role.collectionID] = struct{}{}
	}
	result := make([]string, 0, len(set))
	for collectionID := range set {
		result = append(result, collectionID)
	}
	sort.Strings(result)
	return result
}

func (c *relationCompiler) outputCollectionIDs() []string {
	set := make(map[string]struct{})
	for _, role := range c.roles {
		if role.outputSchema.CollectionID != "" {
			set[role.outputSchema.CollectionID] = struct{}{}
		}
	}
	result := make([]string, 0, len(set))
	for collectionID := range set {
		result = append(result, collectionID)
	}
	sort.Strings(result)
	return result
}

// SourceCollectionIDs returns the sorted physical source closure used by the plan.
func (p *Plan) SourceCollectionIDs() []string {
	if p == nil {
		return nil
	}
	return append([]string(nil), p.sourceCollectionIDs...)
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
	owners := make(map[uint32]string)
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
		if owner, exists := owners[shortID]; exists && owner != role.collectionID {
			return fmt.Errorf(
				"bind source short IDs: short ID %d identifies both %q and %q",
				shortID,
				owner,
				role.collectionID,
			)
		}
		owners[shortID] = role.collectionID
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
	sourceCollectionIDs []string,
	outputCollectionIDs []string,
) (string, error) {
	viewBytes, err := marshalFingerprintCollection(view)
	if err != nil {
		return "", fmt.Errorf("encode view: %w", err)
	}
	physical := make(map[string]struct{}, len(sourceCollectionIDs))
	used := make(map[string]struct{}, len(sourceCollectionIDs)+len(outputCollectionIDs))
	for _, collectionID := range sourceCollectionIDs {
		physical[collectionID] = struct{}{}
		used[collectionID] = struct{}{}
	}
	for _, collectionID := range outputCollectionIDs {
		used[collectionID] = struct{}{}
	}

	sourceSet := make(map[string][]byte)
	historyVersions := make(map[string]struct{})
	for _, source := range sources {
		if _, ok := used[source.CollectionID]; !ok || source.CollectionID == view.CollectionID {
			continue
		}
		encoded, err := marshalFingerprintCollection(source)
		if err != nil {
			return "", fmt.Errorf("encode source %q: %w", source.VersionID, err)
		}
		sourceSet[string(encoded)] = encoded
		if _, ok := physical[source.CollectionID]; ok {
			historyVersions[source.VersionID] = struct{}{}
		}
	}
	sourceBytes := make([][]byte, 0, len(sourceSet))
	for _, encoded := range sourceSet {
		sourceBytes = append(sourceBytes, encoded)
	}
	sort.Slice(sourceBytes, func(i, j int) bool { return bytes.Compare(sourceBytes[i], sourceBytes[j]) < 0 })

	sortedMigrations := make([]MigrationIdentity, 0, len(migrations))
	for _, migration := range migrations {
		_, sourceUsed := historyVersions[migration.SourceVersionID]
		_, destinationUsed := historyVersions[migration.DestinationVersionID]
		if sourceUsed && destinationUsed {
			sortedMigrations = append(sortedMigrations, migration)
		}
	}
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
