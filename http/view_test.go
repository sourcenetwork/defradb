// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/internal/datastore"
	internalDB "github.com/sourcenetwork/defradb/internal/db"
)

func TestViewLifecycleHTTPRoundTrip(t *testing.T) {
	db := setupDatabase(t)
	handler, err := NewHandler(db, nil)
	require.NoError(t, err)
	defer handler.Close()

	server := httptest.NewServer(handler)
	defer server.Close()
	httpClient, err := NewClient(server.URL)
	require.NoError(t, err)

	_, err = httpClient.AddView(
		context.Background(),
		`User { name }`,
		`type UserView @materialized(if: true, incremental: true) { name: String }`,
	)
	require.NoError(t, err)

	selection := options.Views().SetCollectionName("UserView")
	require.NoError(t, httpClient.FlushViews(context.Background(), selection))
	status, err := httpClient.ListViewStatus(context.Background(), selection)
	require.NoError(t, err)
	require.Len(t, status, 1)
	require.Equal(t, "UserView", status[0].Name)
	require.True(t, status[0].IsIncremental)

	require.NoError(t, httpClient.RepairViews(context.Background(), selection))
	require.NoError(t, httpClient.FlushViews(context.Background(), selection))

	_, err = httpClient.AddView(
		context.Background(),
		`User { name }`,
		`type ManualUserView @materialized(if: true) { name: String }`,
	)
	require.NoError(t, err)
	manualSelection := options.Views().SetCollectionName("ManualUserView")
	require.ErrorIs(t, httpClient.RepairViews(context.Background(), manualSelection), client.ErrViewNotIncremental)
	require.ErrorIs(t, httpClient.FlushViews(context.Background(), manualSelection), client.ErrViewNotIncremental)
}

func TestViewLifecycleHTTPClientEncodesSelectionAndDecodesStatus(t *testing.T) {
	expectedQuery := url.Values{
		"name":              {"UserView"},
		"version_id":        {"version-id"},
		"collection_id":     {"collection-id"},
		"collection_set_id": {"collection-set-id"},
		"get_inactive":      {"true"},
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		require.Equal(t, expectedQuery, req.URL.Query())
		switch req.URL.Path {
		case "/api/v1/view/status":
			require.Equal(t, http.MethodGet, req.Method)
			rw.Header().Set("Content-Type", "application/json")
			_, err := rw.Write([]byte(`[{
				"name":"UserView",
				"collectionID":"collection-id",
				"versionID":"version-id",
				"isIncremental":true,
				"lifecycle":"building",
				"reason":"reason-code",
				"fingerprint":"fingerprint",
				"classifierReason":"classifier-code",
				"pending":{"dirty":1,"invalidations":2,"continuations":3,"assemblies":4,"scans":5,"bytes":6,"oldestUnixMilli":7},
				"evaluationErrors":8,
				"stepCount":9,
				"build":{"sourcesDone":10,"sourcesTotal":11}
			}]`))
			require.NoError(t, err)
		case "/api/v1/view/repair", "/api/v1/view/flush":
			require.Equal(t, http.MethodPost, req.Method)
		default:
			t.Fatalf("unexpected lifecycle path %q", req.URL.Path)
		}
	}))
	defer server.Close()

	httpClient, err := NewClient(server.URL)
	require.NoError(t, err)
	selection := options.Views().
		SetCollectionName("UserView").
		SetVersionID("version-id").
		SetCollectionID("collection-id").
		SetCollectionSetID("collection-set-id").
		SetGetInactive(true)

	status, err := httpClient.ListViewStatus(context.Background(), selection)
	require.NoError(t, err)
	require.Equal(t, []client.ViewStatus{{
		Name:             "UserView",
		CollectionID:     "collection-id",
		VersionID:        "version-id",
		IsIncremental:    true,
		Lifecycle:        "building",
		Reason:           "reason-code",
		Fingerprint:      "fingerprint",
		ClassifierReason: "classifier-code",
		Pending: client.ViewPendingWork{
			Dirty:           1,
			Invalidations:   2,
			Continuations:   3,
			Assemblies:      4,
			Scans:           5,
			Bytes:           6,
			OldestUnixMilli: 7,
		},
		EvaluationErrors: 8,
		StepCount:        9,
		Build: client.ViewBuildProgress{
			SourcesDone:  10,
			SourcesTotal: 11,
		},
	}}, status)
	require.NoError(t, httpClient.RepairViews(context.Background(), selection))
	require.NoError(t, httpClient.FlushViews(context.Background(), selection))
	require.Equal(t, int32(3), requests.Load())
}

func TestViewLifecycleHTTPRejectsTransactions(t *testing.T) {
	db := setupDatabase(t)
	handler, err := NewHandler(db, nil)
	require.NoError(t, err)
	defer handler.Close()

	server := httptest.NewServer(handler)
	defer server.Close()
	httpClient, err := NewClient(server.URL)
	require.NoError(t, err)
	txn, err := httpClient.NewTxn(false)
	require.NoError(t, err)
	defer txn.Discard()

	ctx := datastore.CtxSetFromClientTxn(context.Background(), txn)
	_, err = httpClient.ListViewStatus(ctx)
	require.EqualError(t, err, ErrViewOperationInTransaction.Error())
	require.EqualError(t, httpClient.RepairViews(ctx), ErrViewOperationInTransaction.Error())
	require.EqualError(t, httpClient.FlushViews(ctx), ErrViewOperationInTransaction.Error())
}

func TestViewLifecycleHTTPConflictCodes(t *testing.T) {
	for _, test := range []struct {
		err  error
		code string
	}{
		{client.ErrViewDegraded, errCodeViewDegraded},
		{client.ErrViewNotIncremental, errCodeViewNotIncremental},
		{internalDB.ErrViewInactive, errCodeViewInactive},
	} {
		t.Run(test.code, func(t *testing.T) {
			body, err := json.Marshal(errorResponse{test.err})
			require.NoError(t, err)
			require.JSONEq(t, `{"error":"`+test.err.Error()+`","code":"`+test.code+`"}`, string(body))

			var decoded errorResponse
			require.NoError(t, json.Unmarshal(body, &decoded))
			require.ErrorIs(t, decoded.Error, test.err)
			require.Equal(t, http.StatusConflict, httpStatusFromError(test.err))
		})
	}

	require.Equal(t, http.StatusRequestTimeout, httpStatusFromError(context.Canceled))
	require.Equal(t, http.StatusRequestTimeout, httpStatusFromError(context.DeadlineExceeded))
}
