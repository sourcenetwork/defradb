// Copyright 2023 Democratized Data Foundation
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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	sse "github.com/vito/go-sse/sse"

	"github.com/sourcenetwork/lens/host-go/config/model"

	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/utils"

	"github.com/sourcenetwork/immutable"

	acpIdentity "github.com/sourcenetwork/defradb/acp/identity"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/crypto"
	"github.com/sourcenetwork/defradb/internal/identity"
	"github.com/sourcenetwork/graphql-go/language/ast"
	"github.com/sourcenetwork/graphql-go/language/parser"
	"github.com/sourcenetwork/graphql-go/language/source"
)

var _ client.TxnStore = (*Client)(nil)

// Client implements the client.TxnStore interface over HTTP.
type Client struct {
	http *httpClient
}

func NewClient(rawURL string) (*Client, error) {
	httpClient, err := newHttpClient(rawURL)
	if err != nil {
		return nil, err
	}
	return &Client{httpClient}, nil
}

// NewInsecureClient returns a Client that skips TLS certificate verification.
// Only use for loopback health checks against a server with a self-signed cert.
func NewInsecureClient(rawURL string) (*Client, error) {
	httpClient, err := newInsecureHttpClient(rawURL)
	if err != nil {
		return nil, err
	}
	return &Client{httpClient}, nil
}

func (c *Client) NewTxn(readOnly bool) (client.Txn, error) {
	return c.newTxn(readOnly, immutable.None[time.Duration]())
}

// NewTxnWithTTL creates a new HTTP transaction with the given idle TTL.
func (c *Client) NewTxnWithTTL(readOnly bool, txnTTL time.Duration) (client.Txn, error) {
	return c.newTxn(readOnly, immutable.Some(txnTTL))
}

func (c *Client) newTxn(readOnly bool, txnTTL immutable.Option[time.Duration]) (client.Txn, error) {
	query := url.Values{}
	if readOnly {
		query.Add("read_only", "true")
	}
	if txnTTL.HasValue() {
		query.Add("ttl", txnTTL.Value().String())
	}

	methodURL := c.http.apiURL.JoinPath("tx")
	methodURL.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, methodURL.String(), nil)
	if err != nil {
		return nil, err
	}
	var txRes CreateTxResponse
	if err := c.http.requestJson(req, &txRes); err != nil {
		return nil, err
	}
	return &Transaction{&Client{c.http}, txRes.ID}, nil
}

func (c *Client) BasicImport(ctx context.Context, filepath string) error {
	methodURL := c.http.apiURL.JoinPath("backup", "import")

	body, err := json.Marshal(&client.BackupConfig{Filepath: filepath})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, methodURL.String(), bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	_, err = c.http.request(req)
	return err
}

func (c *Client) BasicExport(
	ctx context.Context,
	filepath string,
	opts ...options.Enumerable[options.BasicExportOptions],
) error {
	opt := utils.NewOptions(opts...)

	methodURL := c.http.apiURL.JoinPath("backup", "export")

	config := &client.BackupConfig{
		Filepath:    filepath,
		Format:      opt.Format,
		Pretty:      opt.Pretty,
		Collections: opt.Collections,
	}

	body, err := json.Marshal(config)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, methodURL.String(), bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	_, err = c.http.request(req)
	return err
}

func (c *Client) ListActions(
	ctx context.Context,
	opts ...options.Enumerable[options.ListActionsOptions],
) ([]client.ActionExecution, error) {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("actions")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, methodURL.String(), nil)
	if err != nil {
		return nil, err
	}

	var res []client.ActionExecution
	if err := c.http.requestJson(req, &res); err != nil {
		return nil, err
	}

	return res, nil
}

func (c *Client) AddCollection(
	ctx context.Context,
	sdl string,
	opts ...options.Enumerable[options.AddCollectionOptions],
) ([]client.CollectionVersion, error) {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("collections")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, methodURL.String(), strings.NewReader(sdl))
	if err != nil {
		return nil, err
	}
	var cols []client.CollectionVersion
	if err := c.http.requestJson(req, &cols); err != nil {
		return nil, err
	}
	return cols, nil
}

type patchCollectionRequest struct {
	Patch     string
	Migration immutable.Option[model.Lens]
}

func (c *Client) PatchCollection(
	ctx context.Context,
	patch string,
	migration immutable.Option[model.Lens],
	opts ...options.Enumerable[options.PatchCollectionOptions],
) error {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("collections")

	body, err := json.Marshal(patchCollectionRequest{patch, migration})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, methodURL.String(), bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	_, err = c.http.request(req)
	return err
}

func (c *Client) DeleteCollection(
	ctx context.Context,
	names []string,
	opts ...options.Enumerable[options.DeleteCollectionOptions],
) error {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("collections")
	q := methodURL.Query()
	q.Set("name", strings.Join(names, ","))
	if opt.ActiveOnly {
		q.Set("active-only", "true")
	}
	methodURL.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, methodURL.String(), nil)
	if err != nil {
		return err
	}
	_, err = c.http.request(req)
	return err
}

func (c *Client) SetActiveCollectionVersion(
	ctx context.Context,
	collectionVersionID string,
	opts ...options.Enumerable[options.SetActiveCollectionVersionOptions],
) error {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("collections", "default")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, methodURL.String(),
		strings.NewReader(collectionVersionID))
	if err != nil {
		return err
	}
	_, err = c.http.request(req)
	return err
}

type addViewRequest struct {
	Query        string
	SDL          string
	TransformCID immutable.Option[string]
}

func (c *Client) AddView(
	ctx context.Context,
	query string,
	sdl string,
	opts ...options.Enumerable[options.AddViewOptions],
) ([]client.CollectionVersion, error) {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("view")

	body, err := json.Marshal(addViewRequest{query, sdl, opt.TransformCID})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, methodURL.String(), bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}

	var descriptions []client.CollectionVersion
	if err := c.http.requestJson(req, &descriptions); err != nil {
		return nil, err
	}

	return descriptions, nil
}

func (c *Client) RefreshViews(ctx context.Context, opts ...options.Enumerable[options.RefreshViewsOptions]) error {
	methodURL := c.http.apiURL.JoinPath("view", "refresh")
	params := url.Values{}
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())
	if opt.CollectionName.HasValue() {
		params.Add("name", opt.CollectionName.Value())
	}
	if opt.VersionID.HasValue() {
		params.Add("version_id", opt.VersionID.Value())
	}
	if opt.CollectionID.HasValue() {
		params.Add("collection_id", opt.CollectionID.Value())
	}
	if opt.GetInactive.HasValue() {
		params.Add("get_inactive", strconv.FormatBool(opt.GetInactive.Value()))
	}
	methodURL.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, methodURL.String(), nil)
	if err != nil {
		return err
	}

	_, err = c.http.request(req)
	return err
}

func (c *Client) ListViewStatus(
	ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions],
) ([]client.ViewStatus, error) {
	req, err := c.newViewRequest(ctx, http.MethodGet, "status", opts...)
	if err != nil {
		return nil, err
	}

	var status []client.ViewStatus
	if err := c.http.requestJson(req, &status); err != nil {
		return nil, err
	}
	return status, nil
}

func (c *Client) RepairViews(
	ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions],
) error {
	req, err := c.newViewRequest(ctx, http.MethodPost, "repair", opts...)
	if err != nil {
		return err
	}
	_, err = c.http.request(req)
	return err
}

func (c *Client) FlushViews(
	ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions],
) error {
	req, err := c.newViewRequest(ctx, http.MethodPost, "flush", opts...)
	if err != nil {
		return err
	}
	_, err = c.http.request(req)
	return err
}

func (c *Client) newViewRequest(
	ctx context.Context,
	method string,
	action string,
	opts ...options.Enumerable[options.ViewOptions],
) (*http.Request, error) {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("view", action)
	params := url.Values{}
	if opt.CollectionName.HasValue() {
		params.Add("name", opt.CollectionName.Value())
	}
	if opt.VersionID.HasValue() {
		params.Add("version_id", opt.VersionID.Value())
	}
	if opt.CollectionID.HasValue() {
		params.Add("collection_id", opt.CollectionID.Value())
	}
	if opt.CollectionSetID.HasValue() {
		params.Add("collection_set_id", opt.CollectionSetID.Value())
	}
	if opt.GetInactive.HasValue() {
		params.Add("get_inactive", strconv.FormatBool(opt.GetInactive.Value()))
	}
	methodURL.RawQuery = params.Encode()

	return http.NewRequestWithContext(ctx, method, methodURL.String(), nil)
}

func (c *Client) SetMigration(
	ctx context.Context,
	config client.LensConfig,
	opts ...options.Enumerable[options.SetMigrationOptions],
) (string, error) {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("collections", "migrations")

	body, err := json.Marshal(config)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, methodURL.String(), bytes.NewBuffer(body))
	if err != nil {
		return "", err
	}

	var res SetMigrationResponse
	if err := c.http.requestJson(req, &res); err != nil {
		return "", err
	}

	return res.LensID, nil
}

func (c *Client) AddLens(
	ctx context.Context,
	lens model.Lens,
	opts ...options.Enumerable[options.AddLensOptions],
) (string, error) {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("lens")

	body, err := json.Marshal(AddLensRequest{Lens: lens})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, methodURL.String(), bytes.NewBuffer(body))
	if err != nil {
		return "", err
	}

	var res AddLensResponse
	if err := c.http.requestJson(req, &res); err != nil {
		return "", err
	}

	return res.LensID, nil
}

func (c *Client) ListLenses(
	ctx context.Context,
	opts ...options.Enumerable[options.ListLensesOptions],
) (map[string]model.Lens, error) {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("lens")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, methodURL.String(), nil)
	if err != nil {
		return nil, err
	}

	var res ListLensesResponse
	if err := c.http.requestJson(req, &res); err != nil {
		return nil, err
	}

	return res.Lenses, nil
}

func (c *Client) GetCollectionByName(
	ctx context.Context,
	name client.CollectionName,
	opts ...options.Enumerable[options.GetCollectionByNameOptions],
) (client.Collection, error) {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	colsOpt := options.WithIdentity(options.GetCollections(), opt.GetIdentity())
	cols, err := c.GetCollections(ctx, options.GetCollections().SetCollectionName(name), colsOpt)
	if err != nil {
		return nil, err
	}

	if len(cols) == 0 {
		return nil, NewErrCollectionNotFound(name)
	}

	// cols will always have length == 1 here
	return cols[0], nil
}

func (c *Client) GetCollections(
	ctx context.Context,
	opts ...options.Enumerable[options.GetCollectionsOptions],
) ([]client.Collection, error) {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	// If there is an explicit transaction, we need to get it to attach to the collection
	txn, hadTxn := datastore.CtxTryGetClientTxn(ctx)

	methodURL := c.http.apiURL.JoinPath("collections")
	params := url.Values{}
	if opt.CollectionName.HasValue() {
		params.Add("name", opt.CollectionName.Value())
	}
	if opt.VersionID.HasValue() {
		params.Add("version_id", opt.VersionID.Value())
	}
	if opt.CollectionID.HasValue() {
		params.Add("collection_id", opt.CollectionID.Value())
	}
	if opt.GetInactive.HasValue() {
		params.Add("get_inactive", strconv.FormatBool(opt.GetInactive.Value()))
	}
	methodURL.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, methodURL.String(), nil)
	if err != nil {
		return nil, err
	}
	var descriptions []client.CollectionVersion
	if err := c.http.requestJson(req, &descriptions); err != nil {
		return nil, err
	}
	collections := make([]client.Collection, len(descriptions))

	var txnOpt immutable.Option[client.Txn]
	if hadTxn {
		txnOpt = immutable.Some(txn)
	} else {
		txnOpt = immutable.None[client.Txn]()
	}

	for i, d := range descriptions {
		collections[i] = &Collection{c.http, d, txnOpt}
	}
	return collections, nil
}

func (c *Client) ListIndexes(
	ctx context.Context,
	opts ...options.Enumerable[options.ListIndexesOptions],
) (map[client.CollectionName][]client.ListIndexesResult, error) {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("collections", "indexes")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, methodURL.String(), nil)
	if err != nil {
		return nil, err
	}
	var indexes map[client.CollectionName][]client.ListIndexesResult
	if err := c.http.requestJson(req, &indexes); err != nil {
		return nil, err
	}
	return indexes, nil
}

func (c *Client) ListAllEncryptedIndexes(
	ctx context.Context,
	opts ...options.Enumerable[options.ListAllEncryptedIndexesOptions],
) (map[client.CollectionName][]client.EncryptedIndexDescription, error) {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())
	methodURL := c.http.apiURL.JoinPath("encrypted-indexes")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, methodURL.String(), nil)
	if err != nil {
		return nil, err
	}
	var indexes map[client.CollectionName][]client.EncryptedIndexDescription
	if err := c.http.requestJson(req, &indexes); err != nil {
		return nil, err
	}
	return indexes, nil
}

func (c *Client) ExecRequest(
	ctx context.Context,
	query string,
	opts ...options.Enumerable[options.ExecRequestOptions],
) *client.RequestResult {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())
	methodURL := c.http.apiURL.JoinPath("graphql")
	result := &client.RequestResult{}

	gqlRequest := &GraphQLRequest{
		Query: query,
	}
	if opt.OperationName.HasValue() {
		gqlRequest.OperationName = opt.OperationName.Value()
	}
	gqlRequest.Variables = opt.Variables

	body, err := json.Marshal(gqlRequest)
	if err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
		return result
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, methodURL.String(), bytes.NewBuffer(body))
	if err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
		return result
	}

	err = c.http.setDefaultHeaders(req)
	if err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
		return result
	}

	op, err := parseGraphQLOperation(query)
	if err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
		return result
	}

	if op == ast.OperationTypeSubscription {
		req.Header.Set("Accept", sseAcceptHeader)
	}

	res, err := c.http.client.Do(req)
	if err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
		return result
	}
	if res.Header.Get("Content-Type") == sseAcceptHeader {
		result.Subscription = c.execRequestSubscription(res.Body)
		return result
	}
	// ignore close errors because they have
	// no perceivable effect on the end user
	// and cannot be reconciled easily
	defer res.Body.Close() //nolint:errcheck

	data, err := io.ReadAll(res.Body)
	if err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
		return result
	}
	// Non-200 responses from middleware (e.g. invalid/unknown transaction ID) use
	// the {"error": "..."} envelope rather than the GraphQL {"errors": [...]} one.
	// Convert those so the error surfaces to the caller instead of being silently
	// swallowed as {"data": null}.
	if res.StatusCode != http.StatusOK {
		var raw map[string]any
		if jsonErr := json.Unmarshal(data, &raw); jsonErr == nil {
			if errMsg, ok := raw["error"].(string); ok {
				result.GQL.Errors = append(result.GQL.Errors, client.ReviveError(errMsg))
				return result
			}
		}
		// If the body isn't of the form {"error": "..."}, wrap the raw body in a raw error.
		errMsg := fmt.Sprintf(
			"server returned non-200 status %d: %s",
			res.StatusCode, bytes.TrimSpace(data),
		)
		result.GQL.Errors = append(result.GQL.Errors, fmt.Errorf("%s", errMsg))
		return result
	}
	if err = json.Unmarshal(data, &result.GQL); err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
		return result
	}
	return result
}

func (c *Client) execRequestSubscription(r io.ReadCloser) chan client.GQLResult {
	resCh := make(chan client.GQLResult)
	go func() {
		eventReader := sse.NewReadCloser(r)
		defer func() {
			// ignore close errors because the status
			// and body of the request are already
			// checked and it cannot be handled properly
			eventReader.Close() //nolint:errcheck
			close(resCh)
		}()

		for {
			evt, err := eventReader.Next()
			if err != nil {
				return
			}
			var res client.GQLResult
			if err := json.Unmarshal(evt.Data, &res); err != nil {
				res.Errors = append(res.Errors, err)
			}
			resCh <- res
		}
	}()

	return resCh
}

func (c *Client) PrintDump(ctx context.Context) error {
	methodURL := c.http.apiURL.JoinPath("debug", "dump")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, methodURL.String(), nil)
	if err != nil {
		return err
	}
	_, err = c.http.request(req)
	return err
}

func (c *Client) Purge(ctx context.Context) error {
	methodURL := c.http.apiURL.JoinPath("purge")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, methodURL.String(), nil)
	if err != nil {
		return err
	}
	_, err = c.http.request(req)
	return err
}

func (c *Client) HealthCheck(ctx context.Context) error {
	methodURL := c.http.baseURL.JoinPath("health-check")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, methodURL.String(), nil)
	if err != nil {
		return err
	}
	_, err = c.http.request(req)
	return err
}

func (c *Client) GetNodeOptions(ctx context.Context) (map[string]any, error) {
	methodURL := c.http.apiURL.JoinPath("node", "options")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, methodURL.String(), nil)
	if err != nil {
		return nil, err
	}
	var opts map[string]any
	if err := c.http.requestJson(req, &opts); err != nil {
		return nil, err
	}
	return opts, nil
}

func (c *Client) GetNodeIdentity(ctx context.Context) (immutable.Option[acpIdentity.PublicRawIdentity], error) {
	methodURL := c.http.apiURL.JoinPath("node", "identity")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, methodURL.String(), nil)
	if err != nil {
		return immutable.None[acpIdentity.PublicRawIdentity](), err
	}
	var ident immutable.Option[acpIdentity.PublicRawIdentity]
	if err := c.http.requestJson(req, &ident); err != nil {
		return immutable.None[acpIdentity.PublicRawIdentity](), err
	}
	return ident, err
}

func (c *Client) VerifySignature(
	ctx context.Context,
	cid string,
	pubKey crypto.PublicKey,
	opts ...options.Enumerable[options.VerifySignatureOptions],
) error {
	opt := utils.NewOptions(opts...)
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	methodURL := c.http.apiURL.JoinPath("block", "verify-signature")

	params := url.Values{}
	params.Add("cid", cid)
	params.Add("public-key", pubKey.String())
	params.Add("type", string(pubKey.Type()))
	methodURL.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, methodURL.String(), nil)
	if err != nil {
		return err
	}

	err = c.http.setDefaultHeaders(req)
	if err != nil {
		return err
	}

	_, err = c.http.request(req)
	return err
}

func parseGraphQLQuery(query string) (*ast.Document, error) {
	return parser.Parse(parser.ParseParams{
		Source: &source.Source{
			Body: []byte(query),
			Name: "GraphQL",
		},
	})
}

func parseGraphQLOperation(query string) (string, error) {
	doc, err := parseGraphQLQuery(query)
	if err != nil {
		return "", err
	}

	if len(doc.Definitions) == 0 {
		return "", ErrInvalidGraphQLRequest
	}

	op, ok := doc.Definitions[0].(*ast.OperationDefinition)
	if !ok {
		return "", ErrInvalidGraphQLRequest
	}

	return op.Operation, nil
}
