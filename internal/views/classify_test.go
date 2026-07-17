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
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/immutable"
)

func TestClassifyAccepted(t *testing.T) {
	root, _, resolver := classifierCollections()
	tests := map[string]request.Select{
		"root scalar": {
			ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "title"}}},
		},
		"aliased scalar": {
			ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{
				Name:  "title",
				Alias: immutable.Some("heading"),
			}}},
		},
		"selected doc ID": {
			ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: request.DocIDFieldName}}},
		},
		"root scalar filter with logical operators and alias": {
			Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
				request.FilterOpAnd: []any{
					map[string]any{"title": map[string]any{"_eq": "one"}},
					map[string]any{request.FilterOpOr: []any{
						map[string]any{request.AliasFieldName: map[string]any{
							"title": map[string]any{"_eq": "two"},
						}},
						map[string]any{request.FilterOpNot: map[string]any{
							"age": map[string]any{"_lt": 10},
						}},
					}},
				},
			}})},
			ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "title"}}},
		},
		"root relation ID filter": {
			Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
				request.ToFieldID("child"): map[string]any{"_eq": "bae-abc"},
			}})},
			ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "title"}}},
		},
	}

	for name, query := range tests {
		t.Run(name, func(t *testing.T) {
			source := client.QuerySource{Query: query}
			require.NoError(t, Classify(source, root, resolver, nil))
		})
	}
}

func TestClassifyAcceptsSelectedAndHiddenRelations(t *testing.T) {
	root, _, resolver := classifierCollections()
	tests := map[string]request.Select{
		"selected relation": {
			ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Select{
					Field: request.Field{Name: "child"},
					ChildSelect: request.ChildSelect{Fields: []request.Selection{
						&request.Field{Name: "name"},
					}},
				},
			}},
		},
		"deep selected relation": {
			ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Select{
					Field: request.Field{Name: "child"},
					ChildSelect: request.ChildSelect{Fields: []request.Selection{
						&request.Select{
							Field: request.Field{Name: "grand"},
							ChildSelect: request.ChildSelect{Fields: []request.Selection{
								&request.Field{Name: "name"},
							}},
						},
					}},
				},
			}},
		},
		"hidden deep relation filter": {
			Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
				"child": map[string]any{
					"grand": map[string]any{"name": map[string]any{"_eq": "target"}},
				},
			}})},
			ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Field{Name: "title"},
			}},
		},
	}

	for name, query := range tests {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, Classify(sourceFor(query), root, resolver, nil))
		})
	}
}

func TestClassifyAcceptsSelfRelations(t *testing.T) {
	employee := client.CollectionVersion{
		Name:         "Employee",
		CollectionID: "employee",
		Fields: []client.CollectionFieldDescription{
			{Name: "name", Kind: client.FieldKind_STRING},
			{Name: "manager", Kind: client.NewSelfKind("", false)},
			{Name: "reports", Kind: client.NewSelfKind("", true)},
		},
	}
	source := sourceFor(request.Select{
		Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
			"manager": map[string]any{
				"reports": map[string]any{"name": map[string]any{"_eq": "target"}},
			},
		}})},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Select{
				Field: request.Field{Name: "manager"},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{
					&request.Select{Field: request.Field{Name: "reports"}},
				}},
			},
			&request.Select{
				Field: request.Field{Name: "reports"},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{
					&request.Select{Field: request.Field{Name: "manager"}},
				}},
			},
		}},
	})

	require.NoError(t, Classify(source, employee, collectionResolver(employee), nil))
}

func TestClassifyAcceptsCircularRelativeSelfRelations(t *testing.T) {
	left := client.CollectionVersion{
		Name:         "Left",
		CollectionID: "circle",
		Fields: []client.CollectionFieldDescription{
			{Name: "name", Kind: client.FieldKind_STRING},
			{Name: "next", Kind: client.NewSelfKind("1", false)},
		},
	}
	right := client.CollectionVersion{
		Name:         "Right",
		CollectionID: "circle",
		Fields: []client.CollectionFieldDescription{
			{Name: "prev", Kind: client.NewSelfKind("0", false)},
		},
	}
	resolved := 0
	resolver := func(
		_ client.CollectionVersion,
		kind client.FieldKind,
	) (client.CollectionVersion, bool, error) {
		self, ok := kind.(*client.SelfKind)
		if !ok {
			return client.CollectionVersion{}, false, nil
		}
		resolved++
		if self.RelativeID == "0" {
			return left, true, nil
		}
		if self.RelativeID == "1" {
			return right, true, nil
		}
		return client.CollectionVersion{}, false, nil
	}
	source := sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
		&request.Select{
			Field: request.Field{Name: "next"},
			ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Select{
					Field: request.Field{Name: "prev"},
					ChildSelect: request.ChildSelect{Fields: []request.Selection{
						&request.Field{Name: "name"},
					}},
				},
			}},
		},
	}}})

	require.NoError(t, Classify(source, left, resolver, nil))
	require.Equal(t, 2, resolved)
}

func TestClassifyPermanentReasons(t *testing.T) {
	root, child, resolver := classifierCollections()
	order := immutable.Some(request.OrderBy{})
	limit := immutable.Some(uint64(0))
	offset := immutable.Some(uint64(0))
	groupBy := immutable.Some(request.GroupBy{})

	tests := []struct {
		name   string
		source client.QuerySource
		root   client.CollectionVersion
		code   ReasonCode
	}{
		{
			name: "definition order",
			source: sourceFor(request.Select{
				Orderable: request.Orderable{OrderBy: order},
			}),
			root: root,
			code: ReasonViewDefinitionOrder,
		},
		{
			name: "definition limit",
			source: sourceFor(request.Select{
				Limitable: request.Limitable{Limit: limit},
			}),
			root: root,
			code: ReasonViewDefinitionLimit,
		},
		{
			name: "definition offset",
			source: sourceFor(request.Select{
				Offsetable: request.Offsetable{Offset: offset},
			}),
			root: root,
			code: ReasonViewDefinitionOffset,
		},
		{
			name: "grouped relation",
			source: sourceFor(request.Select{
				Groupable: request.Groupable{GroupBy: groupBy},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{
					&request.Select{Field: request.Field{Name: "child"}},
				}},
			}),
			root: root,
			code: ReasonViewGroupedRelation,
		},
		{
			name: "aggregate contributor relation filter",
			source: sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Aggregate{
					Field: request.Field{Name: request.CountFieldName},
					Targets: []*request.AggregateTarget{{
						HostName: "child",
						Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
							"grand": map[string]any{"name": map[string]any{"_eq": "target"}},
						}})},
					}},
				},
			}}}),
			root: root,
			code: ReasonViewAggregateRelationFilter,
		},
		{
			name: "aggregate target order",
			source: aggregateSource(&request.AggregateTarget{
				HostName:  "child",
				Orderable: request.Orderable{OrderBy: order},
			}),
			root: root,
			code: ReasonViewAggregateTargetOrder,
		},
		{
			name: "aggregate target limit",
			source: aggregateSource(&request.AggregateTarget{
				HostName:  "child",
				Limitable: request.Limitable{Limit: limit},
			}),
			root: root,
			code: ReasonViewAggregateTargetLimit,
		},
		{
			name: "aggregate target offset",
			source: aggregateSource(&request.AggregateTarget{
				HostName:   "child",
				Offsetable: request.Offsetable{Offset: offset},
			}),
			root: root,
			code: ReasonViewAggregateTargetOffset,
		},
		{
			name:   "view source",
			source: scalarSource(),
			root: func(collection client.CollectionVersion) client.CollectionVersion {
				collection.Query = immutable.Some(scalarSource())
				return collection
			}(root),
			code: ReasonViewSource,
		},
		{
			name: "version selection",
			source: sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Select{Field: request.Field{Name: request.VersionFieldName}},
			}}}),
			root: root,
			code: ReasonViewVersion,
		},
		{
			name: "CID target",
			source: sourceFor(request.Select{
				CIDFilter: request.CIDFilter{CIDs: immutable.Some([]string{})},
			}),
			root: root,
			code: ReasonViewCIDTarget,
		},
		{
			name: "document ID target",
			source: sourceFor(request.Select{
				DocIDsFilter: request.DocIDsFilter{DocIDs: immutable.Some([]string{})},
			}),
			root: root,
			code: ReasonViewDocIDTarget,
		},
		{
			name: "show deleted",
			source: sourceFor(request.Select{
				ShowDeleted: true,
			}),
			root: root,
			code: ReasonViewShowDeleted,
		},
		{
			name: "Lens transform",
			source: func() client.QuerySource {
				source := scalarSource()
				source.Transform = immutable.Some("lens-id")
				return source
			}(),
			root: root,
			code: ReasonViewLens,
		},
		{
			name: "similarity",
			source: sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Similarity{Field: request.Field{Name: request.SimilarityFieldName}},
			}}}),
			root: root,
			code: ReasonViewSimilarity,
		},
		{
			name:   "source policy",
			source: scalarSource(),
			root: func(collection client.CollectionVersion) client.CollectionVersion {
				collection.Policy = immutable.Some(client.PolicyDescription{ID: "policy"})
				return collection
			}(root),
			code: ReasonViewSourcePolicy,
		},
		{
			name: "related view source",
			source: sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Select{Field: request.Field{Name: "child"}},
			}}}),
			root: root,
			code: ReasonViewSource,
		},
	}

	child.Query = immutable.Some(scalarSource())
	relatedViewResolver := collectionResolver(root, child, classifierGrandCollection())

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			usedResolver := resolver
			if test.name == "related view source" {
				usedResolver = relatedViewResolver
			}
			err := Classify(test.source, test.root, usedResolver, nil)
			requireReason(t, err, test.code)
		})
	}
}

func TestClassifyAcceptsPhase9Surface(t *testing.T) {
	root, _, resolver := classifierCollections()
	grouped := func(fields []string, selections ...request.Selection) client.QuerySource {
		return sourceFor(request.Select{
			Groupable:   request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: fields})},
			ChildSelect: request.ChildSelect{Fields: selections},
		})
	}
	aggregate := func(name string, targets ...*request.AggregateTarget) *request.Aggregate {
		return &request.Aggregate{Field: request.Field{Name: name}, Targets: targets}
	}
	selected := func(selections ...request.Selection) client.QuerySource {
		return sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: selections}})
	}

	tests := map[string]client.QuerySource{
		"single scalar group key": grouped([]string{"age"}, &request.Field{Name: "age"}),
		"multiple scalar group keys": grouped(
			[]string{"age", "title"},
			&request.Field{Name: "age"},
			&request.Field{Name: "title"},
		),
		"nillable scalar group key": grouped(
			[]string{"nickname"},
			&request.Field{Name: "nickname"},
		),
		"empty group key": grouped(nil, aggregate(
			request.CountFieldName,
			&request.AggregateTarget{HostName: request.GroupFieldName},
		)),
		"aliased group": grouped([]string{"age"}, &request.Select{
			Field: request.Field{Name: request.GroupFieldName, Alias: immutable.Some("members")},
			ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Field{Name: "title"},
			}},
		}),
		"all five aggregates": selected(
			aggregate(request.CountFieldName, &request.AggregateTarget{HostName: "age"}),
			aggregate(request.SumFieldName, &request.AggregateTarget{HostName: "age"}),
			aggregate(request.AverageFieldName, &request.AggregateTarget{HostName: "age"}),
			aggregate(request.MinFieldName, &request.AggregateTarget{HostName: "age"}),
			aggregate(request.MaxFieldName, &request.AggregateTarget{HostName: "age"}),
		),
		"inline array aggregate": selected(
			aggregate(request.SumFieldName, &request.AggregateTarget{HostName: "scores"}),
		),
		"inline contribution filter": selected(aggregate(request.CountFieldName, &request.AggregateTarget{
			HostName: "scores",
			Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
				"_gt": 0,
			}})},
		})),
		"related aggregate": selected(aggregate(request.SumFieldName, &request.AggregateTarget{
			HostName:  "child",
			ChildName: immutable.Some("score"),
		})),
		"grouped related aggregate": grouped([]string{"age"}, aggregate(request.SumFieldName, &request.AggregateTarget{
			HostName:  "child",
			ChildName: immutable.Some("score"),
		})),
		"own-field contribution filter": selected(aggregate(request.CountFieldName, &request.AggregateTarget{
			HostName: "child",
			Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
				"name": map[string]any{"_eq": "target"},
			}})},
		})),
		"multiple aggregate targets": selected(aggregate(
			request.SumFieldName,
			&request.AggregateTarget{HostName: "age"},
			&request.AggregateTarget{HostName: "child", ChildName: immutable.Some("score")},
		)),
		"selected relation beside aggregate": selected(
			&request.Select{
				Field: request.Field{Name: "child"},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{
					&request.Field{Name: "name"},
				}},
			},
			aggregate(request.CountFieldName, &request.AggregateTarget{HostName: "child"}),
		),
		"root local filter beside aggregate": sourceFor(request.Select{
			Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
				"title": map[string]any{"_eq": "target"},
			}})},
			ChildSelect: request.ChildSelect{Fields: []request.Selection{
				aggregate(request.CountFieldName, &request.AggregateTarget{HostName: "child"}),
			}},
		}),
		"grouped relation filter": sourceFor(request.Select{
			Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{"age"}})},
			Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
				"child": map[string]any{"name": map[string]any{"_eq": "target"}},
			}})},
			ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Field{Name: "age"},
			}},
		}),
		"aggregate alias filter": sourceFor(request.Select{
			Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
				request.AliasFieldName: map[string]any{
					"total": map[string]any{"_gt": 0},
				},
			}})},
			ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Aggregate{
					Field:   request.Field{Name: request.SumFieldName, Alias: immutable.Some("total")},
					Targets: []*request.AggregateTarget{{HostName: "age"}},
				},
			}},
		}),
	}

	for name, source := range tests {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, Classify(source, root, resolver, nil))
		})
	}
}

func TestClassifyAcceptsAggregateAliasWithoutRelationTraversal(t *testing.T) {
	root, child, _ := classifierCollections()
	child.Policy = immutable.Some(client.PolicyDescription{ID: "policy"})
	source := sourceFor(request.Select{
		Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
			request.AliasFieldName: map[string]any{
				"child": map[string]any{"_gt": 0},
			},
		}})},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Aggregate{
				Field:   request.Field{Name: request.SumFieldName, Alias: immutable.Some("child")},
				Targets: []*request.AggregateTarget{{HostName: "age"}},
			},
		}},
	})

	require.NoError(t, Classify(source, root, collectionResolver(root, child, classifierGrandCollection()), nil))
}

func TestClassifyPhase9ResidualReasons(t *testing.T) {
	root, _, resolver := classifierCollections()
	order := immutable.Some(request.OrderBy{})
	limit := immutable.Some(uint64(1))
	offset := immutable.Some(uint64(1))
	tests := []struct {
		name   string
		source client.QuerySource
		code   ReasonCode
		path   []string
	}{
		{
			name: "nested group by",
			source: sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Select{
					Field:     request.Field{Name: "child"},
					Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{"name"}})},
				},
			}}}),
			code: ReasonViewGroupByPhase3,
			path: []string{"child", "groupBy"},
		},
		{
			name: "aggregate target group by",
			source: aggregateSource(&request.AggregateTarget{
				HostName:  "child",
				Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{"name"}})},
			}),
			code: ReasonViewGroupByPhase3,
			path: []string{request.CountFieldName, "child", "groupBy"},
		},
		{
			name: "relation group key",
			source: sourceFor(request.Select{
				Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{"child"}})},
			}),
			code: ReasonViewGroupedRelation,
			path: []string{"groupBy", "child"},
		},
		{
			name: "group outside root grouping",
			source: sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Select{Field: request.Field{Name: request.GroupFieldName}},
			}}}),
			code: ReasonViewAggregatePhase3,
			path: []string{request.GroupFieldName},
		},
		{
			name: "aggregate nested inside group",
			source: sourceFor(request.Select{
				Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{"age"}})},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{
					&request.Select{
						Field: request.Field{Name: request.GroupFieldName},
						ChildSelect: request.ChildSelect{Fields: []request.Selection{
							&request.Aggregate{Field: request.Field{Name: request.CountFieldName}},
						}},
					},
				}},
			}),
			code: ReasonViewAggregatePhase3,
			path: []string{request.GroupFieldName, request.CountFieldName},
		},
		{
			name: "group aggregate target outside root grouping",
			source: aggregateSource(&request.AggregateTarget{
				HostName: request.GroupFieldName,
			}),
			code: ReasonViewAggregatePhase3,
			path: []string{request.CountFieldName, request.GroupFieldName},
		},
		{
			name: "grouped relation selection",
			source: sourceFor(request.Select{
				Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{"age"}})},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{
					&request.Select{Field: request.Field{Name: "child"}},
				}},
			}),
			code: ReasonViewGroupedRelation,
			path: []string{"child"},
		},
		{
			name: "grouped group member relation selection",
			source: sourceFor(request.Select{
				Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{"age"}})},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{
					&request.Select{
						Field: request.Field{Name: request.GroupFieldName},
						ChildSelect: request.ChildSelect{Fields: []request.Selection{
							&request.Select{Field: request.Field{Name: "child"}},
						}},
					},
				}},
			}),
			code: ReasonViewGroupedRelation,
			path: []string{request.GroupFieldName, "child"},
		},
		{
			name:   "aggregate target order",
			source: aggregateSource(&request.AggregateTarget{HostName: "child", Orderable: request.Orderable{OrderBy: order}}),
			code:   ReasonViewAggregateTargetOrder,
			path:   []string{request.CountFieldName, "child", "order"},
		},
		{
			name: "aggregate target limit",
			source: aggregateSource(&request.AggregateTarget{
				HostName:  "child",
				Limitable: request.Limitable{Limit: limit},
			}),
			code: ReasonViewAggregateTargetLimit,
			path: []string{request.CountFieldName, "child", "limit"},
		},
		{
			name: "aggregate target offset",
			source: aggregateSource(&request.AggregateTarget{
				HostName:   "child",
				Offsetable: request.Offsetable{Offset: offset},
			}),
			code: ReasonViewAggregateTargetOffset,
			path: []string{request.CountFieldName, "child", "offset"},
		},
		{
			name: "aggregate contribution relation filter",
			source: aggregateSource(&request.AggregateTarget{
				HostName: "child",
				Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
					"grand": map[string]any{"name": map[string]any{"_eq": "target"}},
				}})},
			}),
			code: ReasonViewAggregateRelationFilter,
			path: []string{request.CountFieldName, "child", "filter", "grand"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requireReasonPath(t, Classify(test.source, root, resolver, nil), test.code, test.path)
		})
	}
}

func TestClassifyAcceptsAliasedRelationFilters(t *testing.T) {
	root, child, _ := classifierCollections()
	root.Fields[4].Name = "zchild"
	baseResolver := collectionResolver(root, child, classifierGrandCollection())
	resolved := 0
	resolver := func(
		host client.CollectionVersion,
		kind client.FieldKind,
	) (client.CollectionVersion, bool, error) {
		resolved++
		return baseResolver(host, kind)
	}
	source := sourceFor(request.Select{
		Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
			request.AliasFieldName: map[string]any{
				"kid": map[string]any{"name": map[string]any{"_eq": "target"}},
			},
		}})},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Select{
			Field: request.Field{Name: "zchild", Alias: immutable.Some("kid")},
		}}},
	})

	require.NoError(t, Classify(source, root, resolver, nil))
	require.Equal(t, 2, resolved)
}

func TestClassifyResolvesRelatedSourceMetadata(t *testing.T) {
	root, child, _ := classifierCollections()
	source := sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
		&request.Select{Field: request.Field{Name: "child"}},
	}}})
	tests := []struct {
		name  string
		child client.CollectionVersion
		code  ReasonCode
	}{
		{
			name: "view",
			child: func(collection client.CollectionVersion) client.CollectionVersion {
				collection.Query = immutable.Some(scalarSource())
				return collection
			}(child),
			code: ReasonViewSource,
		},
		{
			name: "Lens chain",
			child: func(collection client.CollectionVersion) client.CollectionVersion {
				collection.PreviousVersion = immutable.Some(client.CollectionSource{Transform: immutable.Some("lens-id")})
				return collection
			}(child),
			code: ReasonViewLens,
		},
		{
			name: "policy",
			child: func(collection client.CollectionVersion) client.CollectionVersion {
				collection.Policy = immutable.Some(client.PolicyDescription{ID: "policy"})
				return collection
			}(child),
			code: ReasonViewSourcePolicy,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolver := collectionResolver(root, test.child, classifierGrandCollection())
			requireReason(t, Classify(source, root, resolver, nil), test.code)
		})
	}
}

func TestClassifyResolvesDeepHiddenRelationMetadata(t *testing.T) {
	root, child, _ := classifierCollections()
	grand := classifierGrandCollection()
	grand.Policy = immutable.Some(client.PolicyDescription{ID: "policy"})
	source := sourceFor(request.Select{
		Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
			"child": map[string]any{
				"grand": map[string]any{"name": map[string]any{"_eq": "target"}},
			},
		}})},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Field{Name: "title"},
		}},
	})

	err := Classify(source, root, collectionResolver(root, child, grand), nil)
	requireReason(t, err, ReasonViewSourcePolicy)
	var unsupported *UnsupportedError
	require.ErrorAs(t, err, &unsupported)
	require.Equal(t, []string{"filter", "child", "grand"}, unsupported.Path)
}

func TestClassifyInspectsFullSourceHistory(t *testing.T) {
	root, _, resolver := classifierCollections()
	root.VersionID = "current"
	root.CollectionID = "root"
	root.PreviousVersion = immutable.Some(client.CollectionSource{SourceCollectionID: "previous"})
	previous := root
	previous.VersionID = "previous"
	previous.PreviousVersion = immutable.Some(client.CollectionSource{
		SourceCollectionID: "oldest",
		Transform:          immutable.Some("lens-id"),
	})

	requireReason(
		t,
		Classify(scalarSource(), root, resolver, func(client.CollectionVersion) []client.CollectionVersion {
			return []client.CollectionVersion{root, previous}
		}),
		ReasonViewLens,
	)
}

func TestClassifyPermanentFindingsOutrankTemporaryFindings(t *testing.T) {
	root, _, resolver := classifierCollections()
	source := sourceFor(request.Select{
		Orderable: request.Orderable{OrderBy: immutable.Some(request.OrderBy{})},
		Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{})},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Select{Field: request.Field{Name: "child"}},
			&request.Aggregate{
				Field:   request.Field{Name: request.CountFieldName},
				Targets: []*request.AggregateTarget{{HostName: "child"}},
			},
		},
		}})

	requireReason(t, Classify(source, root, resolver, nil), ReasonViewDefinitionOrder)

	source.Query.OrderBy = immutable.None[request.OrderBy]()
	source.Query.Fields = []request.Selection{&request.Aggregate{
		Field: request.Field{Name: request.CountFieldName},
		Targets: []*request.AggregateTarget{{
			HostName:  "child",
			Limitable: request.Limitable{Limit: immutable.Some(uint64(1))},
			Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{})},
		}},
	}}
	requireReason(t, Classify(source, root, resolver, nil), ReasonViewAggregateTargetLimit)
}

func TestClassifyDefinitionClausesAreDetectedAtAnyDepth(t *testing.T) {
	root, _, resolver := classifierCollections()
	source := sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
		&request.Select{
			Field: request.Field{Name: "child"},
			ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Select{
					Field:      request.Field{Name: "grand"},
					Offsetable: request.Offsetable{Offset: immutable.Some(uint64(0))},
				},
			}},
		},
	}}})

	requireReason(t, Classify(source, root, resolver, nil), ReasonViewDefinitionOffset)

	commitSource := sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
		&request.CommitSelect{
			Field:     request.Field{Name: request.CommitsName},
			Orderable: request.Orderable{OrderBy: immutable.Some(request.OrderBy{})},
		},
	}}})
	requireReason(t, Classify(commitSource, root, resolver, nil), ReasonViewDefinitionOrder)
}

func TestClassifyIsDeterministic(t *testing.T) {
	root, child, _ := classifierCollections()
	child.Policy = immutable.Some(client.PolicyDescription{ID: "policy"})
	resolver := collectionResolver(root, child, classifierGrandCollection())
	source := sourceFor(request.Select{
		Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
			request.FilterOpOr: []any{
				map[string]any{"other": map[string]any{"name": map[string]any{"_eq": "x"}}},
				map[string]any{"child": map[string]any{"name": map[string]any{"_eq": "y"}}},
			},
		}})},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Select{Field: request.Field{Name: "other"}},
			&request.Select{Field: request.Field{Name: "child"}},
		}},
	})

	var expected string
	for i := 0; i < 500; i++ {
		err := Classify(source, root, resolver, nil)
		requireReason(t, err, ReasonViewSourcePolicy)
		if i == 0 {
			expected = err.Error()
		}
		require.Equal(t, expected, err.Error())
	}
	var unsupported *UnsupportedError
	require.ErrorAs(t, Classify(source, root, resolver, nil), &unsupported)
	require.Equal(t, []string{"child"}, unsupported.Path)
}

func TestReasonHandlesWrappedErrors(t *testing.T) {
	err := fmt.Errorf("classify view: %w", &UnsupportedError{
		Code: ReasonViewSimilarity,
		Path: []string{request.SimilarityFieldName},
	})
	code, ok := Reason(err)
	require.True(t, ok)
	require.Equal(t, ReasonViewSimilarity, code)

	code, ok = Reason(errors.New("other"))
	require.False(t, ok)
	require.Empty(t, code)
}

func TestClassifyReturnsResolverErrors(t *testing.T) {
	root, _, _ := classifierCollections()
	expected := errors.New("resolver failed")
	resolver := func(client.CollectionVersion, client.FieldKind) (client.CollectionVersion, bool, error) {
		return client.CollectionVersion{}, false, expected
	}
	source := sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
		&request.Select{Field: request.Field{Name: "child"}},
	}}})

	require.ErrorIs(t, Classify(source, root, resolver, nil), expected)
}

func sourceFor(query request.Select) client.QuerySource {
	query.Field = request.Field{Name: "Root"}
	return client.QuerySource{Query: query}
}

func scalarSource() client.QuerySource {
	return sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
		&request.Field{Name: "title"},
	}}})
}

func aggregateSource(target *request.AggregateTarget) client.QuerySource {
	return sourceFor(request.Select{ChildSelect: request.ChildSelect{Fields: []request.Selection{
		&request.Aggregate{
			Field:   request.Field{Name: request.CountFieldName},
			Targets: []*request.AggregateTarget{target},
		},
	}}})
}

func classifierCollections() (client.CollectionVersion, client.CollectionVersion, RelatedResolver) {
	grand := classifierGrandCollection()
	root := client.CollectionVersion{
		Name:         "Root",
		CollectionID: "root",
		Fields: []client.CollectionFieldDescription{
			{Name: "title", Kind: client.FieldKind_STRING},
			{Name: "age", Kind: client.FieldKind_INT},
			{Name: "nickname", Kind: client.FieldKind_NILLABLE_STRING},
			{Name: "scores", Kind: client.FieldKind_INT_ARRAY},
			{Name: "child", Kind: client.NewCollectionKind("child", false)},
			{Name: "other", Kind: client.NewCollectionKind("child", false)},
		},
	}
	child := client.CollectionVersion{
		Name:         "Child",
		CollectionID: "child",
		Fields: []client.CollectionFieldDescription{
			{Name: "name", Kind: client.FieldKind_STRING},
			{Name: "score", Kind: client.FieldKind_INT},
			{Name: "grand", Kind: client.NewCollectionKind("grand", false)},
		},
	}
	return root, child, collectionResolver(root, child, grand)
}

func classifierGrandCollection() client.CollectionVersion {
	return client.CollectionVersion{
		Name:         "Grand",
		CollectionID: "grand",
		Fields: []client.CollectionFieldDescription{
			{Name: "name", Kind: client.FieldKind_STRING},
		},
	}
}

func collectionResolver(collections ...client.CollectionVersion) RelatedResolver {
	return func(
		host client.CollectionVersion,
		kind client.FieldKind,
	) (client.CollectionVersion, bool, error) {
		switch typed := kind.(type) {
		case *client.CollectionKind:
			for _, collection := range collections {
				if collection.CollectionID == typed.CollectionID {
					return collection, true, nil
				}
			}
		case *client.SelfKind:
			if typed.RelativeID == "" {
				return host, true, nil
			}
		}
		return client.CollectionVersion{}, false, nil
	}
}

func requireReason(t *testing.T, err error, expected ReasonCode) {
	t.Helper()
	require.Error(t, err)
	actual, ok := Reason(err)
	require.True(t, ok)
	require.Equal(t, expected, actual)
}

func requireReasonPath(t *testing.T, err error, expected ReasonCode, expectedPath []string) {
	t.Helper()
	requireReason(t, err, expected)
	var unsupported *UnsupportedError
	require.ErrorAs(t, err, &unsupported)
	require.Equal(t, expectedPath, unsupported.Path)
}
