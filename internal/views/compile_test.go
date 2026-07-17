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
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/dataflow"
	"github.com/sourcenetwork/defradb/internal/query/semantics"
	"github.com/sourcenetwork/immutable"
)

func TestCompileProjectionUnion(t *testing.T) {
	source := compilerSource()
	query := request.Select{
		Field: request.Field{Name: source.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Field{Name: "name", Alias: immutable.Some("display")},
			&request.Field{Name: "other", Alias: immutable.Some("age")},
		}},
		Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
			request.FilterOpAnd: []any{
				map[string]any{request.AliasFieldName: map[string]any{
					"age": map[string]any{"_eq": int64(42)},
				}},
				map[string]any{request.FilterOpOr: []any{
					map[string]any{request.DocIDFieldName: map[string]any{"_eq": "bae-root"}},
					map[string]any{request.FilterOpNot: map[string]any{
						request.ToFieldID("author"): map[string]any{"_eq": "bae-author"},
					}},
				}},
			},
		}})},
	}
	view := compilerView(query)
	view.Fields = []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "age", Kind: client.FieldKind_STRING},
		{Name: "display", Kind: client.FieldKind_STRING},
	}

	plan, err := Compile(view, map[string]client.CollectionVersion{source.Name: source}, nil)
	require.NoError(t, err)
	require.False(t, plan.Grouped)
	require.Empty(t, plan.GroupFields)
	require.Empty(t, plan.ByCollection)
	require.Len(t, plan.Roles, 1)

	role, ok := plan.Roles[rootSourceID]
	require.True(t, ok)
	require.Equal(t, source, role.source)
	require.Equal(t, []int{0, 1, 2, 3, 4}, role.projection,
		"the compiler must union the two selected fields with the independently expected filter fields")

	input := core.Doc{
		Hidden:              true,
		Fields:              core.DocFields{"bae-root", "bae-author", int64(42), "Ada", "rendered-age", "untouched"},
		CollectionVersionID: source.VersionID,
	}
	projected := role.project(input)
	require.Equal(t, core.DocFields{"bae-root", "bae-author", int64(42), "Ada", "rendered-age", nil}, projected.Fields)
	require.True(t, projected.Hidden)
	require.Equal(t, input.CollectionVersionID, projected.CollectionVersionID)

	changedOnlyOutsideProjection := input
	changedOnlyOutsideProjection.Fields = append(core.DocFields(nil), input.Fields...)
	changedOnlyOutsideProjection.Fields[5] = "changed but irrelevant"
	require.Equal(t, projected, role.project(changedOnlyOutsideProjection),
		"a write touching only an unprojected field must project to a no-op")

	for _, position := range []int{0, 1, 2, 3, 4} {
		changed := input
		changed.Fields = append(core.DocFields(nil), input.Fields...)
		changed.Fields[position] = "changed"
		require.NotEqual(t, projected, role.project(changed), "projected position %d must be retained", position)
	}

	require.Equal(t, []fieldAssignment{
		{sourceIndex: 3, destinationIndex: 2},
		{sourceIndex: 4, destinationIndex: 1},
	}, role.output)
	require.Equal(t, affectedRule{id: 1, source: rootSourceID, hops: []affectedHop{}}, plan.rules[1])

	_, ok = plan.Circuit.Nodes[rootProjectNodeID].(dataflow.Transform)
	require.True(t, ok)
	arrange, ok := plan.Circuit.Nodes[rootBaseNodeID].(dataflow.Arrange)
	require.True(t, ok)
	require.Equal(t, rootBaseTraceID, arrange.Trace)
	require.Equal(t, []dataflow.NodeID{rootProjectNodeID}, plan.Circuit.Inputs[rootSourceID])
	require.Equal(t, []dataflow.NodeID{rootBaseNodeID}, plan.Circuit.Edges[rootProjectNodeID])
	require.Equal(t, []dataflow.NodeID{rootProjectNodeID, rootBaseNodeID}, plan.Circuit.Order)
}

func TestCompileAssignmentsPreserveSelectedOccurrences(t *testing.T) {
	source := compilerSource()
	query := request.Select{
		Field: request.Field{Name: source.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Field{Name: "name", Alias: immutable.Some("display")},
			&request.Field{Name: "name", Alias: immutable.Some("title")},
			&request.Field{Name: "other", Alias: immutable.Some("display")},
		}},
	}
	view := compilerView(query)
	view.Fields = []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "display", Kind: client.FieldKind_STRING},
		{Name: "title", Kind: client.FieldKind_STRING},
	}

	plan, err := Compile(view, map[string]client.CollectionVersion{source.Name: source}, nil)
	require.NoError(t, err)
	role := plan.Roles[rootSourceID]

	require.Equal(t, []int{3, 4}, role.projection)
	require.Equal(t, []fieldAssignment{
		{sourceIndex: 3, destinationIndex: 1},
		{sourceIndex: 3, destinationIndex: 2},
		{sourceIndex: 4, destinationIndex: 1},
	}, role.output)
	require.Equal(t, map[string]string{"display": "name", "title": "name"}, role.aliases,
		"filter aliases must keep the first selected occurrence")
}

func TestCompileResolvesRootWithoutLocalState(t *testing.T) {
	for name, key := range map[string]string{
		"source name key":   "Root",
		"collection ID key": "root-collection",
		"version ID key":    "root-v1",
	} {
		t.Run(name, func(t *testing.T) {
			source := compilerSource()
			view := compilerView(compilerQuery())
			originalView := view
			originalSource := source

			plan, err := Compile(view, map[string]client.CollectionVersion{key: source}, nil)
			require.NoError(t, err)
			require.Equal(t, originalView, view)
			require.Equal(t, originalSource, source)
			require.Equal(t, source.CollectionID, plan.Roles[rootSourceID].collectionID)
		})
	}
}

func TestCompileProjectionIsNoOpWhenEveryFieldIsRequired(t *testing.T) {
	source := compilerSource()
	fields := make([]request.Selection, len(source.Fields))
	for index, field := range source.Fields {
		fields[index] = &request.Field{Name: field.Name}
	}
	query := compilerQuery()
	query.Fields = fields

	plan, err := Compile(compilerView(query), map[string]client.CollectionVersion{source.Name: source}, nil)
	require.NoError(t, err)
	document := core.Doc{
		Fields:              core.DocFields{"id", "author", int64(7), "name", "other", "kept"},
		CollectionVersionID: source.VersionID,
	}
	require.Equal(t, document, plan.Roles[rootSourceID].project(document))
}

func TestCompileFingerprintIsCanonical(t *testing.T) {
	view, firstSources, migrations := compilerFingerprintInputs()
	first, err := Compile(view, firstSources, migrations)
	require.NoError(t, err)

	root := firstSources["Root"]
	ancestor := firstSources["ancestor"]
	secondSources := map[string]client.CollectionVersion{
		root.VersionID:     root,
		ancestor.VersionID: ancestor,
	}
	secondMigrations := []MigrationIdentity{migrations[1], migrations[0]}
	second, err := Compile(view, secondSources, secondMigrations)
	require.NoError(t, err)

	require.Equal(t, first.Fingerprint, second.Fingerprint)
	require.Len(t, first.Fingerprint, sha256HexLength)
	_, err = hex.DecodeString(first.Fingerprint)
	require.NoError(t, err)
}

func TestCompileFingerprintCoversMeaningfulInputs(t *testing.T) {
	baselineView, baselineSources, baselineMigrations := compilerFingerprintInputs()
	baseline, err := Compile(baselineView, baselineSources, baselineMigrations)
	require.NoError(t, err)

	tests := []struct {
		name   string
		mutate func(*client.CollectionVersion, map[string]client.CollectionVersion, *[]MigrationIdentity)
	}{
		{
			name: "view name",
			mutate: func(view *client.CollectionVersion, _ map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				view.Name = "ChangedView"
			},
		},
		{
			name: "view version",
			mutate: func(view *client.CollectionVersion, _ map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				view.VersionID = "view-v2"
			},
		},
		{
			name: "view collection",
			mutate: func(view *client.CollectionVersion, _ map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				view.CollectionID = "changed-view-collection"
			},
		},
		{
			name: "view field metadata",
			mutate: func(view *client.CollectionVersion, _ map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				view.Fields[1].Size = 9
			},
		},
		{
			name: "stored query alias",
			mutate: func(view *client.CollectionVersion, _ map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				source := view.Query.Value()
				source.Query.Fields[0] = &request.Field{Name: "name", Alias: immutable.Some("renamed")}
				view.Query = immutable.Some(source)
			},
		},
		{
			name: "stored query filter",
			mutate: func(view *client.CollectionVersion, _ map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				source := view.Query.Value()
				source.Query.Filter = immutable.Some(request.Filter{Conditions: map[string]any{
					"age": map[string]any{"_gt": int64(1)},
				}})
				view.Query = immutable.Some(source)
			},
		},
		{
			name: "view transform",
			mutate: func(view *client.CollectionVersion, _ map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				source := view.Query.Value()
				source.Transform = immutable.Some("view-transform")
				view.Query = immutable.Some(source)
			},
		},
		{
			name: "active source version",
			mutate: func(_ *client.CollectionVersion, sources map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				source := sources["Root"]
				source.VersionID = "root-v2"
				sources["Root"] = source
			},
		},
		{
			name: "active source collection",
			mutate: func(_ *client.CollectionVersion, sources map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				source := sources["Root"]
				source.CollectionID = "changed-root-collection"
				sources["Root"] = source
			},
		},
		{
			name: "active source field",
			mutate: func(_ *client.CollectionVersion, sources map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				source := sources["Root"]
				source.Fields[3].FieldID = "changed-field-id"
				sources["Root"] = source
			},
		},
		{
			name: "active source flag",
			mutate: func(_ *client.CollectionVersion, sources map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				source := sources["Root"]
				source.IsActive = false
				sources["Root"] = source
			},
		},
		{
			name: "source relation metadata",
			mutate: func(_ *client.CollectionVersion, sources map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				source := sources["Root"]
				source.Fields[1].RelationName = immutable.Some("author-relation")
				sources["Root"] = source
			},
		},
		{
			name: "source previous version link",
			mutate: func(_ *client.CollectionVersion, sources map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				source := sources["Root"]
				source.PreviousVersion = immutable.Some(client.CollectionSource{
					SourceCollectionID: "different-ancestor",
					Transform:          immutable.Some("edge-transform"),
				})
				sources["Root"] = source
			},
		},
		{
			name: "transitive inactive source",
			mutate: func(_ *client.CollectionVersion, sources map[string]client.CollectionVersion, _ *[]MigrationIdentity) {
				source := sources["ancestor"]
				source.Fields[3].Typ = client.PN_COUNTER
				sources["ancestor"] = source
			},
		},
		{
			name: "migration source",
			mutate: func(_ *client.CollectionVersion, _ map[string]client.CollectionVersion, migrations *[]MigrationIdentity) {
				(*migrations)[0].SourceVersionID = "changed-source"
			},
		},
		{
			name: "migration destination",
			mutate: func(_ *client.CollectionVersion, _ map[string]client.CollectionVersion, migrations *[]MigrationIdentity) {
				(*migrations)[0].DestinationVersionID = "changed-destination"
			},
		},
		{
			name: "migration transform",
			mutate: func(_ *client.CollectionVersion, _ map[string]client.CollectionVersion, migrations *[]MigrationIdentity) {
				(*migrations)[0].TransformID = "changed-transform"
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			view, sources, migrations := compilerFingerprintInputs()
			test.mutate(&view, sources, &migrations)
			changed, err := Compile(view, sources, migrations)
			require.NoError(t, err)
			require.NotEqual(t, baseline.Fingerprint, changed.Fingerprint)
		})
	}
}

func TestCompileFingerprintExcludesIndexes(t *testing.T) {
	view, sources, migrations := compilerFingerprintInputs()
	baseline, err := Compile(view, sources, migrations)
	require.NoError(t, err)

	view.Indexes = []client.IndexDescription{{
		Name: "view-index",
		ID:   17,
		Fields: []client.IndexedFieldDescription{{
			Name:       "name",
			Descending: true,
		}},
		Unique: true,
	}}
	view.EncryptedIndexes = []client.EncryptedIndexDescription{{
		FieldName: "name",
		Type:      client.EncryptedIndexTypeEquality,
	}}
	root := sources["Root"]
	root.Indexes = []client.IndexDescription{{Name: "source-index", ID: 21}}
	root.EncryptedIndexes = []client.EncryptedIndexDescription{{
		FieldName: "other",
		Type:      client.EncryptedIndexTypeEquality,
	}}
	sources["Root"] = root

	withIndexes, err := Compile(view, sources, migrations)
	require.NoError(t, err)
	require.Equal(t, baseline.Fingerprint, withIndexes.Fingerprint)

	view.Indexes = []client.IndexDescription{}
	view.EncryptedIndexes = []client.EncryptedIndexDescription{}
	root.Indexes = []client.IndexDescription{}
	root.EncryptedIndexes = []client.EncryptedIndexDescription{}
	sources["Root"] = root
	withEmptyIndexes, err := Compile(view, sources, migrations)
	require.NoError(t, err)
	require.Equal(t, baseline.Fingerprint, withEmptyIndexes.Fingerprint)
}

func TestBindSourceShortIDsIsAtomic(t *testing.T) {
	source := compilerSource()
	plan, err := Compile(
		compilerView(compilerQuery()),
		map[string]client.CollectionVersion{source.Name: source},
		nil,
	)
	require.NoError(t, err)
	require.Empty(t, plan.ByCollection)

	err = plan.BindSourceShortIDs(map[string]uint32{source.CollectionID: 0})
	require.Error(t, err)
	require.Empty(t, plan.ByCollection)

	err = plan.BindSourceShortIDs(map[string]uint32{})
	require.Error(t, err)
	require.Empty(t, plan.ByCollection)
	multiRole := *plan
	multiRole.Roles = map[dataflow.SourceID]sourcePlan{
		rootSourceID: plan.Roles[rootSourceID],
		"second":     {input: "second", collectionID: "second-collection"},
	}
	multiRole.ByCollection = make(map[uint32][]dataflow.SourceID)
	err = multiRole.BindSourceShortIDs(map[string]uint32{source.CollectionID: 37})
	require.Error(t, err)
	require.Empty(t, multiRole.ByCollection, "a missing later role must not publish earlier bindings")
	err = multiRole.BindSourceShortIDs(map[string]uint32{
		source.CollectionID: 37,
		"second-collection": 0,
	})
	require.Error(t, err)
	require.Empty(t, multiRole.ByCollection, "a zero later role must not publish earlier bindings")

	err = multiRole.BindSourceShortIDs(map[string]uint32{
		source.CollectionID: 37,
		"second-collection": 37,
	})
	require.Error(t, err)
	require.Empty(t, multiRole.ByCollection, "a short-ID collision must not publish any bindings")

	require.NoError(t, plan.BindSourceShortIDs(map[string]uint32{
		source.CollectionID: 37,
		"unused":            99,
	}))
	expected := map[uint32][]dataflow.SourceID{37: {rootSourceID}}
	require.Equal(t, expected, plan.ByCollection)

	err = plan.BindSourceShortIDs(map[string]uint32{source.CollectionID: 0})
	require.Error(t, err)
	require.Equal(t, expected, plan.ByCollection, "a failed rebind must not partially replace an existing binding")

	err = plan.BindSourceShortIDs(nil)
	require.Error(t, err)
	require.Equal(t, expected, plan.ByCollection, "a missing rebind must leave all prior bindings intact")
}

func TestCompileRelationCarrierDirections(t *testing.T) {
	for _, childCarries := range []bool{true, false} {
		name := "parent carrier"
		if childCarries {
			name = "child carrier"
		}
		t.Run(name, func(t *testing.T) {
			view, sources, parent, child, relationField := relationCompilerFixture(childCarries)
			plan, err := Compile(view, sources, nil)
			require.NoError(t, err)
			childID := selectedRoleID(rootSourceID, 0, relationField)
			edgeID := relationEdgeID("e:" + string(childID))
			edge := plan.edges[edgeID]
			require.Equal(t, rootSourceID, edge.parent)
			require.Equal(t, childID, edge.child)
			require.Equal(t, sources["child-output-v1"], plan.Roles[childID].outputSchema)
			require.Equal(t, relationField == "children", edge.many)
			require.Equal(t, dataflow.TraceID(string(edgeID)+".fk"), edge.arrangementID)
			carrier := rootSourceID
			carrierField := request.ToFieldID(relationField)
			if childCarries {
				carrier = childID
				carrierField = request.ToFieldID("parent")
			}
			require.Equal(t, carrier, edge.fkRole)
			carrierRole := plan.Roles[carrier]
			carrierIndex := -1
			for index, field := range carrierRole.source.Fields {
				if field.Name == carrierField {
					carrierIndex = index
				}
			}
			require.Equal(t, carrierIndex, edge.fkIndex)
			require.Contains(t, carrierRole.projection, carrierIndex)
			keyNode := dataflow.NodeID(string(edgeID) + ".key")
			arrangeNode := dataflow.NodeID(string(edgeID) + ".arrange")
			_, ok := plan.Circuit.Nodes[keyNode].(dataflow.Transform)
			require.True(t, ok)
			arrange, ok := plan.Circuit.Nodes[arrangeNode].(dataflow.Arrange)
			require.True(t, ok)
			require.Equal(t, edge.arrangementID, arrange.Trace)
			require.Equal(t, []string{child.CollectionID, parent.CollectionID}, plan.SourceCollectionIDs())
		})
	}
}

func TestCompileDeepMixedAffectedRules(t *testing.T) {
	view, sources, _, child, _ := relationCompilerFixture(true)
	grand := client.CollectionVersion{
		Name: "Grand", VersionID: "grand-v1", CollectionID: "grand-collection", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "name", Kind: client.FieldKind_STRING},
			{Name: "children", Kind: client.NewCollectionKind(child.CollectionID, true), RelationName: immutable.Some("child-grand")},
		},
	}
	child.Fields = append(child.Fields,
		client.CollectionFieldDescription{Name: request.ToFieldID("grand"), Kind: client.FieldKind_DocID, IsPrimary: true, RelationName: immutable.Some("child-grand")},
		client.CollectionFieldDescription{Name: "grand", Kind: client.NewCollectionKind(grand.CollectionID, false), IsPrimary: true, RelationName: immutable.Some("child-grand")},
	)
	sources[child.VersionID] = child
	sources[grand.VersionID] = grand
	outputGrand := client.CollectionVersion{
		Name: "GrandOut", VersionID: "grand-out-v1", CollectionID: "grand-output", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "name", Kind: client.FieldKind_STRING},
		},
	}
	outputChild := sources["child-output-v1"]
	outputChild.Fields = append(outputChild.Fields,
		client.CollectionFieldDescription{Name: "grand", Kind: client.NewCollectionKind(outputGrand.CollectionID, false)},
	)
	sources[outputChild.VersionID] = outputChild
	sources[outputGrand.VersionID] = outputGrand
	query := view.Query.Value()
	require.IsType(t, &request.Select{}, query.Query.Fields[0])
	childSelect, ok := query.Query.Fields[0].(*request.Select)
	require.True(t, ok)
	childSelect.Fields = append(childSelect.Fields, &request.Select{
		Field:       request.Field{Name: "grand"},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "name"}}},
	})
	view.Query = immutable.Some(query)
	plan, err := Compile(view, sources, nil)
	require.NoError(t, err)
	childID := selectedRoleID(rootSourceID, 0, "children")
	grandID := selectedRoleID(childID, 1, "grand")
	var rule affectedRule
	for _, candidate := range plan.rules {
		if candidate.source == grandID {
			rule = candidate
		}
	}
	require.Len(t, rule.hops, 2)
	require.Equal(t, affectedHopReverseScan, rule.hops[0].mode)
	require.Equal(t, affectedHopDirectFK, rule.hops[1].mode)
}

func TestCompileHiddenRelationProjectionClosure(t *testing.T) {
	view, sources, _, _, _ := relationCompilerFixture(true)
	query := view.Query.Value()
	query.Query.Fields = []request.Selection{&request.Field{Name: "name"}}
	query.Query.Filter = immutable.Some(request.Filter{Conditions: map[string]any{
		"children": map[string]any{"title": map[string]any{"_eq": "wanted"}},
	}})
	view.Query = immutable.Some(query)
	view.Fields = []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "name", Kind: client.FieldKind_STRING},
	}
	plan, err := Compile(view, sources, nil)
	require.NoError(t, err)
	childID := hiddenRoleID(rootSourceID, "children")
	edge := plan.edges[relationEdgeID("e:"+string(childID))]
	require.True(t, edge.hidden)
	require.Empty(t, edge.destinationIndexes)
	child := plan.Roles[childID]
	require.Contains(t, child.projection, edge.fkIndex)
	_, ok := child.source.GetFieldByName("title")
	require.True(t, ok)
	require.Contains(t, child.projection, 2)
	require.Greater(t, plan.Roles[rootSourceID].evalWidth, len(plan.Roles[rootSourceID].source.Fields))
}

func TestCompileRepeatedSelfRolesAndDeterminism(t *testing.T) {
	employee := client.CollectionVersion{
		Name: "Employee", VersionID: "employee-v1", CollectionID: "employee", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: request.ToFieldID("manager"), Kind: client.FieldKind_DocID, IsPrimary: true, RelationName: immutable.Some("org")},
			{Name: "manager", Kind: client.NewSelfKind("", false), IsPrimary: true, RelationName: immutable.Some("org")},
			{Name: "reports", Kind: client.NewSelfKind("", true), RelationName: immutable.Some("org")},
			{Name: "name", Kind: client.FieldKind_STRING},
		},
	}
	query := request.Select{
		Field: request.Field{Name: employee.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Select{Field: request.Field{Name: "manager", Alias: immutable.Some("boss")}, ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "name"}}}},
			&request.Select{Field: request.Field{Name: "manager", Alias: immutable.Some("mentor")}, ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "name"}}}},
			&request.Select{Field: request.Field{Name: "reports"}, ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "name"}}}},
		}},
	}
	view := compilerView(query)
	view.Fields = []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "boss", Kind: client.NewSelfKind("", false)},
		{Name: "mentor", Kind: client.NewSelfKind("", false)},
		{Name: "reports", Kind: client.NewSelfKind("", true)},
	}
	first, err := Compile(view, map[string]client.CollectionVersion{"Employee": employee}, nil)
	require.NoError(t, err)
	require.Len(t, first.Roles, 4)
	require.Len(t, first.edges, 3)
	for _, roleID := range []dataflow.SourceID{
		rootSourceID,
		"root/s0:7:manager",
		"root/s1:7:manager",
		"root/s2:7:reports",
	} {
		require.Contains(t, first.Roles, roleID)
	}
	for _, roleID := range []dataflow.SourceID{
		"root/s0:7:manager",
		"root/s1:7:manager",
		"root/s2:7:reports",
	} {
		require.Equal(t, view, first.Roles[roleID].outputSchema)
	}
	require.NoError(t, first.BindSourceShortIDs(map[string]uint32{employee.CollectionID: 9}))
	require.Len(t, first.ByCollection[9], 4)
	require.Equal(t, []string{employee.CollectionID}, first.SourceCollectionIDs())
	closure := first.SourceCollectionIDs()
	closure[0] = "mutated"
	require.Equal(t, []string{employee.CollectionID}, first.SourceCollectionIDs())
	second, err := Compile(view, map[string]client.CollectionVersion{"unrelated-key": employee}, nil)
	require.NoError(t, err)
	require.Equal(t, first.Fingerprint, second.Fingerprint)
	require.Equal(t, first.Circuit.Order, second.Circuit.Order)

	unrelated := compilerSource()
	unrelated.CollectionID, unrelated.VersionID, unrelated.Name = "unused", "unused-v1", "Unused"
	withUnrelated, err := Compile(view, map[string]client.CollectionVersion{
		"Employee": employee,
		"Unused":   unrelated,
	}, nil)
	require.NoError(t, err)
	require.Equal(t, first.Fingerprint, withUnrelated.Fingerprint)
}

func TestCompileGroupedMetadataAndKeyRoundTrip(t *testing.T) {
	source := compilerSource()
	source.Fields = append(source.Fields,
		client.CollectionFieldDescription{Name: "region", Kind: client.FieldKind_NILLABLE_STRING},
		client.CollectionFieldDescription{Name: "token", Kind: client.FieldKind_NILLABLE_BLOB},
	)
	query := request.Select{
		Field: request.Field{Name: source.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Field{Name: "token"},
			&request.Field{Name: "region"},
		}},
		Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{"region", "token"}})},
	}
	view := compilerView(query)
	view.Fields = []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "token", Kind: client.FieldKind_NILLABLE_BLOB},
		{Name: "region", Kind: client.FieldKind_NILLABLE_STRING},
	}

	plan, err := Compile(view, map[string]client.CollectionVersion{source.Name: source}, nil)
	require.NoError(t, err)
	require.True(t, plan.Grouped)
	require.Equal(t, rootGroupTraceID, plan.groupTraceID)
	require.Equal(t, []groupField{
		{Name: "region", Kind: client.FieldKind_NILLABLE_STRING, sourceIndex: 6, destinationIndexes: []int{2}},
		{Name: "token", Kind: client.FieldKind_NILLABLE_BLOB, sourceIndex: 7, destinationIndexes: []int{1}},
	}, plan.GroupFields)
	require.Equal(t, []int{6, 7}, plan.Roles[rootSourceID].projection)

	row := core.Doc{Fields: make(core.DocFields, len(source.Fields))}
	row.Fields[6] = nil
	row.Fields[7] = []byte{}
	key, err := plan.encodeGroupKey(row)
	require.NoError(t, err)
	decoded, err := plan.decodeGroupKey(key)
	require.NoError(t, err)
	require.Equal(t, []any{nil, []byte{}}, decoded)
	row.Fields[7] = nil
	nilBytesKey, err := plan.encodeGroupKey(row)
	require.NoError(t, err)
	require.NotEqual(t, key, nilBytesKey, "nil and empty bytes must be distinct group keys")
	row.Fields[7] = []byte{}

	row.Fields[6] = ""
	emptyStringKey, err := plan.encodeGroupKey(row)
	require.NoError(t, err)
	require.NotEqual(t, key, emptyStringKey, "nil and an empty scalar value must be distinct group keys")

	_, err = plan.decodeGroupKey(append(append([]byte{}, emptyStringKey...), 0))
	require.Error(t, err, "trailing group-key bytes must be rejected")
	row.Fields[6] = int64(1)
	_, err = plan.encodeGroupKey(row)
	require.Error(t, err, "projected values incompatible with group metadata must fail")

	require.IsType(t, dataflow.Transform{}, plan.Circuit.Nodes[rootProjectNodeID])
	require.IsType(t, dataflow.Arrange{}, plan.Circuit.Nodes[rootBaseNodeID])
	require.IsType(t, groupKeyNode{}, plan.Circuit.Nodes[rootGroupKeyNodeID])
	groupArrange, ok := plan.Circuit.Nodes[rootGroupArrangeNodeID].(dataflow.Arrange)
	require.True(t, ok)
	require.Equal(t, rootGroupTraceID, groupArrange.Trace)
	require.Equal(t, []dataflow.NodeID{rootBaseNodeID, rootGroupKeyNodeID}, plan.Circuit.Edges[rootProjectNodeID])
	require.Equal(t, []dataflow.NodeID{rootGroupArrangeNodeID}, plan.Circuit.Edges[rootGroupKeyNodeID])
	require.Equal(t, []dataflow.NodeID{
		rootProjectNodeID,
		rootBaseNodeID,
		rootGroupKeyNodeID,
		rootGroupArrangeNodeID,
	}, plan.Circuit.Order)
}

func TestCompileGroupedEmptyFieldList(t *testing.T) {
	source := compilerSource()
	query := compilerQuery()
	query.GroupBy = immutable.Some(request.GroupBy{Fields: []string{}})
	plan, err := Compile(compilerView(query), map[string]client.CollectionVersion{source.Name: source}, nil)
	require.NoError(t, err)
	require.True(t, plan.Grouped)
	require.Empty(t, plan.GroupFields)

	key, err := plan.encodeGroupKey(core.Doc{Fields: core.DocFields{"ignored"}})
	require.NoError(t, err)
	require.Empty(t, key)
	decoded, err := plan.decodeGroupKey(key)
	require.NoError(t, err)
	require.Empty(t, decoded)
	require.Contains(t, plan.Circuit.Nodes, rootGroupArrangeNodeID)
	require.Len(t, plan.Circuit.Nodes, 4, "grouping adds exactly one arrangement beside the root base")
}

func TestCompileAggregateKindsTargetsHavingAndProjectionClosure(t *testing.T) {
	view, sources, parent, child, relationName := relationCompilerFixture(true)
	parent.Fields = append(parent.Fields,
		client.CollectionFieldDescription{Name: "amount", Kind: client.FieldKind_INT},
		client.CollectionFieldDescription{Name: "scores", Kind: client.FieldKind_FLOAT32_ARRAY},
		client.CollectionFieldDescription{Name: "category", Kind: client.FieldKind_NILLABLE_STRING},
	)
	child.Fields = append(child.Fields,
		client.CollectionFieldDescription{Name: "score", Kind: client.FieldKind_INT},
	)
	sources[parent.Name] = parent
	sources[child.VersionID] = child
	query := request.Select{
		Field: request.Field{Name: parent.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Aggregate{
				Field:   request.Field{Name: request.CountFieldName, Alias: immutable.Some("itemCount")},
				Targets: []*request.AggregateTarget{{HostName: "scores"}},
			},
			&request.Aggregate{
				Field:   request.Field{Name: request.SumFieldName, Alias: immutable.Some("total")},
				Targets: []*request.AggregateTarget{{HostName: "amount"}},
			},
			&request.Aggregate{
				Field:   request.Field{Name: request.AverageFieldName, Alias: immutable.Some("mean")},
				Targets: []*request.AggregateTarget{{HostName: "scores"}},
			},
			&request.Aggregate{
				Field: request.Field{Name: request.MinFieldName, Alias: immutable.Some("least")},
				Targets: []*request.AggregateTarget{{
					HostName:  relationName,
					ChildName: immutable.Some("score"),
					Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
						"title": map[string]any{"_eq": "kept"},
					}})},
				}},
			},
			&request.Aggregate{
				Field: request.Field{Name: request.MaxFieldName, Alias: immutable.Some("greatest")},
				Targets: []*request.AggregateTarget{{
					HostName:  request.GroupFieldName,
					ChildName: immutable.Some("amount"),
				}},
			},
		}},
		Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
			request.FilterOpAnd: []any{
				map[string]any{"name": map[string]any{"_eq": "Ada"}},
				map[string]any{request.AliasFieldName: map[string]any{"total": map[string]any{"_gt": int64(5)}}},
			},
		}})},
		Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{"category"}})},
	}
	view.Query = immutable.Some(client.QuerySource{Query: query})
	view.Fields = []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "category", Kind: client.FieldKind_NILLABLE_STRING},
		{Name: "itemCount", Kind: client.FieldKind_INT},
		{Name: "total", Kind: client.FieldKind_INT},
		{Name: "mean", Kind: client.FieldKind_FLOAT64},
		{Name: "least", Kind: client.FieldKind_INT},
		{Name: "greatest", Kind: client.FieldKind_INT},
	}

	plan, err := Compile(view, sources, nil)
	require.NoError(t, err)
	root := plan.Roles[rootSourceID]
	require.Equal(t, []int{1, 3, 4, 5}, root.projection,
		"root filter, aggregate targets, and group key must form one projection closure")
	require.Len(t, root.aggregates, 5)
	require.Equal(t, []aggregateKind{
		aggregateCount,
		aggregateSum,
		aggregateAverage,
		aggregateMin,
		aggregateMax,
	}, []aggregateKind{
		root.aggregates[0].kind,
		root.aggregates[1].kind,
		root.aggregates[2].kind,
		root.aggregates[3].kind,
		root.aggregates[4].kind,
	})
	require.Equal(t, []int{6, 7, 8, 9, 11}, []int{
		root.aggregates[0].evalIndex,
		root.aggregates[1].evalIndex,
		root.aggregates[2].evalIndex,
		root.aggregates[3].evalIndex,
		root.aggregates[4].evalIndex,
	})
	require.Equal(t, aggregateTargetField, root.aggregates[0].targets[0].mode)
	require.Equal(t, aggregateTargetField, root.aggregates[1].targets[0].mode)
	require.Equal(t, aggregateTargetField, root.aggregates[2].targets[0].mode)
	require.Equal(t, aggregateTargetRelation, root.aggregates[3].targets[0].mode)
	require.Equal(t, aggregateTargetGroup, root.aggregates[4].targets[0].mode)
	require.Equal(t, semantics.AccumulatorFloat32, root.aggregates[2].targets[0].accumulator)
	require.Equal(t, semantics.ResultInt64, root.aggregates[1].targets[0].result)
	require.True(t, root.aggregates[1].targets[0].integerViaFloat64)
	require.False(t, root.aggregates[4].targets[0].integerViaFloat64)
	require.Equal(t, []string{"itemCount", "total", "mean", "least", "greatest"}, []string{
		root.aggregates[0].responseName,
		root.aggregates[1].responseName,
		root.aggregates[2].responseName,
		root.aggregates[3].responseName,
		root.aggregates[4].responseName,
	})

	hiddenID := aggregateRoleID(rootSourceID, 3, 0, relationName)
	hidden := plan.Roles[hiddenID]
	require.Equal(t, []int{2, 3, 4}, hidden.projection,
		"related value, contribution filter, and FK must all survive projection")
	require.Equal(t, relationEdgeID("e:"+string(hiddenID)), root.aggregates[3].targets[0].edge)
	require.Equal(t, 10, root.aggregates[3].targets[0].hostIndex)
	require.Equal(t, 4, root.aggregates[3].targets[0].valueIndex)

	evaluation := core.Doc{Fields: make(core.DocFields, root.evalWidth)}
	evaluation.Fields[1] = "Ada"
	evaluation.Fields[root.aggregates[1].evalIndex] = int64(6)
	matched, err := root.matcher.Match(evaluation)
	require.NoError(t, err)
	require.True(t, matched, "the member matcher must retain only the nonaggregate filter")
	matched, err = root.aggregates[1].matcher.Match(evaluation)
	require.NoError(t, err)
	require.True(t, matched)
	evaluation.Fields[root.aggregates[1].evalIndex] = int64(5)
	matched, err = root.aggregates[1].matcher.Match(evaluation)
	require.NoError(t, err)
	require.False(t, matched, "the alias HAVING matcher must bind to the aggregate evaluation slot")
}

func TestCompileGroupProjectionAliasesAndMemberFilter(t *testing.T) {
	source := compilerSource()
	source.Fields = append(source.Fields,
		client.CollectionFieldDescription{Name: "region", Kind: client.FieldKind_NILLABLE_STRING},
	)
	members := client.CollectionVersion{
		Name: "MemberOutput", VersionID: "member-output-v1", CollectionID: "member-output", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "label", Kind: client.FieldKind_STRING},
		},
	}
	query := request.Select{
		Field: request.Field{Name: source.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Field{Name: "region"},
			&request.Select{
				Field: request.Field{Name: request.GroupFieldName, Alias: immutable.Some("members")},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{
					&request.Field{Name: "name", Alias: immutable.Some("label")},
				}},
				Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
					"age": map[string]any{"_gt": int64(18)},
				}})},
			},
		}},
		Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{"region"}})},
	}
	view := compilerView(query)
	view.Fields = []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "region", Kind: client.FieldKind_NILLABLE_STRING},
		{Name: "members", Kind: client.NewCollectionKind(members.CollectionID, true)},
	}

	plan, err := Compile(view, map[string]client.CollectionVersion{
		source.Name:       source,
		members.VersionID: members,
	}, nil)
	require.NoError(t, err)
	root := plan.Roles[rootSourceID]
	require.Equal(t, []int{2, 3, 6}, root.projection)
	require.Len(t, root.groups, 1)
	group := root.groups[0]
	require.Equal(t, "members", group.responseName)
	require.Equal(t, []int{2}, group.destinationIndexes)
	require.Equal(t, members, group.outputSchema)
	require.Equal(t, []fieldAssignment{{sourceIndex: 3, destinationIndex: 1}}, group.output)

	member := core.Doc{Fields: make(core.DocFields, len(source.Fields))}
	member.Fields[2] = int64(19)
	matched, err := group.matcher.Match(member)
	require.NoError(t, err)
	require.True(t, matched)
	member.Fields[2] = int64(18)
	matched, err = group.matcher.Match(member)
	require.NoError(t, err)
	require.False(t, matched)
}

func TestCompileSelectedAndAggregateRelationsUseIndependentOccurrences(t *testing.T) {
	view, sources, parent, child, relationName := relationCompilerFixture(true)
	query := request.Select{
		Field: request.Field{Name: parent.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Select{
				Field:       request.Field{Name: relationName},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "title"}}},
				Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
					"title": map[string]any{"_eq": "visible"},
				}})},
			},
			&request.Aggregate{
				Field: request.Field{Name: request.CountFieldName, Alias: immutable.Some("contributionCount")},
				Targets: []*request.AggregateTarget{
					{
						HostName: relationName,
						Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
							"title": map[string]any{"_eq": "contribution"},
						}})},
					},
					{
						HostName: relationName,
						Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
							"title": map[string]any{"_eq": "other"},
						}})},
					},
				},
			},
		}},
	}
	view.Query = immutable.Some(client.QuerySource{Query: query})
	view.Fields = append(view.Fields,
		client.CollectionFieldDescription{Name: "contributionCount", Kind: client.FieldKind_INT},
	)
	sources[parent.Name] = parent
	sources[child.VersionID] = child

	plan, err := Compile(view, sources, nil)
	require.NoError(t, err)
	selectedID := selectedRoleID(rootSourceID, 0, relationName)
	aggregateID := aggregateRoleID(rootSourceID, 1, 0, relationName)
	secondAggregateID := aggregateRoleID(rootSourceID, 1, 1, relationName)
	require.Equal(t, dataflow.SourceID("root/a1:t0:8:children"), aggregateID)
	require.Equal(t, dataflow.SourceID("root/a1:t1:8:children"), secondAggregateID)
	require.Contains(t, plan.Roles, selectedID)
	require.Contains(t, plan.Roles, aggregateID)
	require.Contains(t, plan.Roles, secondAggregateID)
	require.NotEqual(t, selectedID, aggregateID)
	selectedEdge := plan.edges[relationEdgeID("e:"+string(selectedID))]
	aggregateEdge := plan.edges[relationEdgeID("e:"+string(aggregateID))]
	secondAggregateEdge := plan.edges[relationEdgeID("e:"+string(secondAggregateID))]
	require.False(t, selectedEdge.hidden)
	require.True(t, aggregateEdge.hidden)
	require.True(t, secondAggregateEdge.hidden)
	require.NotEqual(t, selectedEdge.id, aggregateEdge.id)
	require.NotEqual(t, aggregateEdge.id, secondAggregateEdge.id)
	require.Equal(t, []relationEdgeID{aggregateEdge.id, secondAggregateEdge.id}, []relationEdgeID{
		plan.Roles[rootSourceID].aggregates[0].targets[0].edge,
		plan.Roles[rootSourceID].aggregates[0].targets[1].edge,
	})

	visibleChild := core.Doc{Fields: make(core.DocFields, len(child.Fields))}
	visibleChild.Fields[2] = "visible"
	matched, err := plan.Roles[selectedID].matcher.Match(visibleChild)
	require.NoError(t, err)
	require.True(t, matched)
	matched, err = plan.Roles[rootSourceID].aggregates[0].targets[0].matcher.Match(visibleChild)
	require.NoError(t, err)
	require.False(t, matched)

	secondSources := map[string]client.CollectionVersion{
		child.VersionID: child,
		parent.Name:     parent,
		"output":        sources["child-output-v1"],
	}
	second, err := Compile(view, secondSources, nil)
	require.NoError(t, err)
	require.Equal(t, plan.Fingerprint, second.Fingerprint)
	require.Equal(t, plan.Circuit.Order, second.Circuit.Order)
	require.Equal(t, plan.Roles[rootSourceID].children, second.Roles[rootSourceID].children)
}

func relationCompilerFixture(childCarries bool) (
	client.CollectionVersion,
	map[string]client.CollectionVersion,
	client.CollectionVersion,
	client.CollectionVersion,
	string,
) {
	parent := client.CollectionVersion{
		Name: "Parent", VersionID: "parent-v1", CollectionID: "parent-collection", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "name", Kind: client.FieldKind_STRING},
		},
	}
	child := client.CollectionVersion{
		Name: "Child", VersionID: "child-v1", CollectionID: "child-collection", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "parent", Kind: client.NewCollectionKind(parent.CollectionID, false), RelationName: immutable.Some("parent-child")},
			{Name: "title", Kind: client.FieldKind_STRING},
		},
	}
	relationField := "featured"
	if childCarries {
		relationField = "children"
		parent.Fields = append(parent.Fields,
			client.CollectionFieldDescription{Name: relationField, Kind: client.NewCollectionKind(child.CollectionID, true), RelationName: immutable.Some("parent-child")},
		)
		child.Fields[1].IsPrimary = true
		child.Fields = append(child.Fields,
			client.CollectionFieldDescription{Name: request.ToFieldID("parent"), Kind: client.FieldKind_DocID, IsPrimary: true, RelationName: immutable.Some("parent-child")},
		)
	} else {
		parent.Fields = append(parent.Fields,
			client.CollectionFieldDescription{Name: request.ToFieldID(relationField), Kind: client.FieldKind_DocID, IsPrimary: true, RelationName: immutable.Some("parent-child")},
			client.CollectionFieldDescription{Name: relationField, Kind: client.NewCollectionKind(child.CollectionID, false), IsPrimary: true, RelationName: immutable.Some("parent-child")},
		)
	}
	outputChild := client.CollectionVersion{
		Name: "ChildOutput", VersionID: "child-output-v1", CollectionID: "child-output", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "title", Kind: client.FieldKind_STRING},
		},
	}
	query := request.Select{
		Field: request.Field{Name: parent.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Select{Field: request.Field{Name: relationField}, ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "title"}}}},
		}},
	}
	view := compilerView(query)
	view.Fields = []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: relationField, Kind: client.NewCollectionKind(outputChild.CollectionID, relationField == "children")},
	}
	return view, map[string]client.CollectionVersion{
		parent.Name:           parent,
		child.VersionID:       child,
		outputChild.VersionID: outputChild,
	}, parent, child, relationField
}

const sha256HexLength = 64

func compilerFingerprintInputs() (
	client.CollectionVersion,
	map[string]client.CollectionVersion,
	[]MigrationIdentity,
) {
	root := compilerSource()
	root.IsActive = true
	root.PreviousVersion = immutable.Some(client.CollectionSource{SourceCollectionID: "root-v0"})
	ancestor := compilerSource()
	ancestor.VersionID = "root-v0"
	ancestor.IsActive = false
	view := compilerView(compilerQuery())
	migrations := []MigrationIdentity{
		{SourceVersionID: "root-v0", DestinationVersionID: "root-v1", TransformID: "forward"},
		{SourceVersionID: "root-v1", DestinationVersionID: "root-v0", TransformID: "inverse"},
	}
	return view, map[string]client.CollectionVersion{
		"Root":     root,
		"ancestor": ancestor,
	}, migrations
}

func compilerQuery() request.Select {
	return request.Select{
		Field: request.Field{Name: "Root"},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Field{Name: "name"},
		}},
	}
}

func compilerView(query request.Select) client.CollectionVersion {
	return client.CollectionVersion{
		Name:         "RootView",
		VersionID:    "view-v1",
		CollectionID: "view-collection",
		Query:        immutable.Some(client.QuerySource{Query: query}),
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "name", Kind: client.FieldKind_STRING},
		},
		IsMaterialized: true,
		IsIncremental:  true,
	}
}

func compilerSource() client.CollectionVersion {
	return client.CollectionVersion{
		Name:         "Root",
		VersionID:    "root-v1",
		CollectionID: "root-collection",
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: request.ToFieldID("author"), Kind: client.FieldKind_DocID},
			{Name: "age", Kind: client.FieldKind_INT},
			{Name: "name", Kind: client.FieldKind_STRING, FieldID: "name-field"},
			{Name: "other", Kind: client.FieldKind_STRING},
			{Name: "untouched", Kind: client.FieldKind_STRING},
		},
	}
}
