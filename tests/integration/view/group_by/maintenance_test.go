// Copyright 2026 Democratized Data Foundation
//
// This file is part of the DefraDB test suite.
//
// The DefraDB test suite is licensed under either:
//
//   (1) GNU Affero General Public License v3
//   (2) Business Source License 1.1
//
// See tests/LICENSE for details.

package group_by

import (
	"testing"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestView_GroupByMaintenance(t *testing.T) {
	actions := []any{
		&action.AddCollection{SDL: `
			type User {
				name: String
				region: String
				score: Int
				include: Boolean
			}
		`},
		&action.AddView{
			Query: `
				User(groupBy: [region], filter: {include: {_eq: true}}) {
					region
					memberCount: COUNT(GROUP: {})
					members: GROUP(filter: {score: {_gt: 10}}) {
						name
						score
					}
				}
			`,
			SDL: `
				type UserView @materialized(if: false) {
					region: String
					memberCount: Int
					members: [UserGroupView]
				}
				interface UserGroupView {
					name: String
					score: Int
				}
			`,
		},
		&action.AddDoc{Doc: `{"name":"A","region":"east","score":5,"include":true}`},
		&action.AddDoc{Doc: `{"name":"B","region":"east","score":20,"include":true}`},
		&action.AddDoc{Doc: `{"name":"C","score":30,"include":true}`},
		&action.AddDoc{Doc: `{"name":"D","region":"west","score":15,"include":false}`},
		groupByMaintenanceRequest(
			groupByRow("east", 2, groupMember("B", 20)),
			groupByRow(nil, 1, groupMember("C", 30)),
		),
		&action.UpdateDoc{DocID: 0, Doc: `{"region":"west"}`},
		groupByMaintenanceRequest(
			groupByRow("east", 1, groupMember("B", 20)),
			groupByRow("west", 1),
			groupByRow(nil, 1, groupMember("C", 30)),
		),
		&action.UpdateDoc{DocID: 1, Doc: `{"include":false}`},
		groupByMaintenanceRequest(
			groupByRow("west", 1),
			groupByRow(nil, 1, groupMember("C", 30)),
		),
		&action.UpdateDoc{DocID: 3, Doc: `{"include":true}`},
		groupByMaintenanceRequest(
			groupByRow("west", 2, groupMember("D", 15)),
			groupByRow(nil, 1, groupMember("C", 30)),
		),
		testUtils.DeleteDoc{CollectionID: 0, DocID: 2},
		groupByMaintenanceRequest(groupByRow("west", 2, groupMember("D", 15))),
	}

	testUtils.ExecuteTestCase(t, testUtils.TestCase{Actions: actions})
}

func groupByMaintenanceRequest(rows ...map[string]any) *action.Request {
	return &action.Request{
		Request: `query {
			UserView {
				region
				memberCount
				members { name score }
			}
		}`,
		Results:           map[string]any{"UserView": rows},
		NonOrderedResults: true,
	}
}

func groupByRow(region any, count int, members ...map[string]any) map[string]any {
	return map[string]any{"region": region, "memberCount": count, "members": members}
}

func groupMember(name string, score int64) map[string]any {
	return map[string]any{"name": name, "score": score}
}
