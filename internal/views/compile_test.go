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
