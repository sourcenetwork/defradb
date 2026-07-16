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

package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/sourcenetwork/lens/host-go/config/model"

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/acp/identity"
	"github.com/sourcenetwork/defradb/cli"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/crypto"
	"github.com/sourcenetwork/defradb/event"
	"github.com/sourcenetwork/defradb/http"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/utils"
	"github.com/sourcenetwork/defradb/node"
)

var _ client.TxnStore = (*Wrapper)(nil)
var _ client.P2P = (*Wrapper)(nil)

type Wrapper struct {
	node         *node.Node
	cmd          *cliWrapper
	handler      *http.Handler
	httpServer   *httptest.Server
	serverCancel context.CancelFunc
}

// NewWrapper takes a Node, and a SourceHub address used to pay for SourceHub transactions.
//
// sourceHubAddress can (and will) be empty when testing non sourceHub ACP implementations.
func NewWrapper(node *node.Node, sourceHubAddress string) (*Wrapper, error) {
	handler, err := http.NewHandler(node.DB, node.Options())
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	handlerWithCtx := http.InjectServerContext(ctx)(handler)
	httpServer := httptest.NewServer(handlerWithCtx)
	cmd := newCliWrapper(httpServer.URL, sourceHubAddress)

	return &Wrapper{
		node:         node,
		cmd:          cmd,
		httpServer:   httpServer,
		handler:      handler,
		serverCancel: cancel,
	}, nil
}

func (w *Wrapper) PeerInfo(ctx context.Context, opts ...options.Enumerable[options.PeerInfoOptions]) ([]string, error) {
	args := []string{"client", "p2p", "info"}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}
	var addresses []string
	if err := json.Unmarshal(data, &addresses); err != nil {
		return nil, err
	}
	return addresses, nil
}

func (w *Wrapper) ActivePeers(
	ctx context.Context,
	opts ...options.Enumerable[options.ActivePeersOptions],
) ([]string, error) {
	args := []string{"client", "p2p", "active-peers"}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}
	var peers []string
	if err := json.Unmarshal(data, &peers); err != nil {
		return nil, err
	}
	return peers, nil
}

func (w *Wrapper) Connect(
	ctx context.Context,
	addresses []string,
	opts ...options.Enumerable[options.ConnectOptions],
) error {
	args := []string{"client", "p2p", "connect"}

	args = append(args, strings.Join(addresses, ","))

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) Disconnect(
	ctx context.Context,
	addresses []string,
	opts ...options.Enumerable[options.DisconnectOptions],
) error {
	args := []string{"client", "p2p", "disconnect"}

	args = append(args, addresses...)

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) AddReplicator(
	ctx context.Context,
	addresses []string,
	opts ...options.Enumerable[options.AddReplicatorOptions],
) error {
	args := []string{"client", "p2p", "replicator", "add"}

	opt := utils.NewOptions(opts...)
	if len(opt.CollectionNames) > 0 {
		args = append(args, "--collection", strings.Join(opt.CollectionNames, ","))
	}

	args = append(args, strings.Join(addresses, ","))
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) DeleteReplicator(
	ctx context.Context,
	id string,
	opts ...options.Enumerable[options.DeleteReplicatorOptions],
) error {
	args := []string{"client", "p2p", "replicator", "delete"}

	opt := utils.NewOptions(opts...)
	if len(opt.CollectionNames) > 0 {
		args = append(args, "--collection", strings.Join(opt.CollectionNames, ","))
	}

	args = append(args, id)
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) ListReplicators(
	ctx context.Context,
	opts ...options.Enumerable[options.ListReplicatorsOptions],
) ([]client.Replicator, error) {
	args := []string{"client", "p2p", "replicator", "list"}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}
	var reps []client.Replicator
	if err := json.Unmarshal(data, &reps); err != nil {
		return nil, err
	}
	return reps, nil
}

func (w *Wrapper) AddP2PCollections(
	ctx context.Context,
	collectionIDs []string,
	opts ...options.Enumerable[options.AddP2PCollectionsOptions],
) error {
	args := []string{"client", "p2p", "collection", "add"}
	args = append(args, strings.Join(collectionIDs, ","))

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) DeleteP2PCollections(
	ctx context.Context,
	collectionIDs []string,
	opts ...options.Enumerable[options.DeleteP2PCollectionsOptions],
) error {
	args := []string{"client", "p2p", "collection", "delete"}
	args = append(args, strings.Join(collectionIDs, ","))

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) ListP2PCollections(
	ctx context.Context,
	opts ...options.Enumerable[options.ListP2PCollectionsOptions],
) ([]string, error) {
	args := []string{"client", "p2p", "collection", "list"}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}
	var cols []string
	if err := json.Unmarshal(data, &cols); err != nil {
		return nil, err
	}
	return cols, nil
}

func (w *Wrapper) AddP2PDocuments(
	ctx context.Context,
	docIDs []string,
	opts ...options.Enumerable[options.AddP2PDocumentsOptions],
) error {
	args := []string{"client", "p2p", "document", "add"}
	args = append(args, strings.Join(docIDs, ","))

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) DeleteP2PDocuments(
	ctx context.Context,
	docIDs []string,
	opts ...options.Enumerable[options.DeleteP2PDocumentsOptions],
) error {
	args := []string{"client", "p2p", "document", "delete"}
	args = append(args, strings.Join(docIDs, ","))

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) ListP2PDocuments(
	ctx context.Context,
	opts ...options.Enumerable[options.ListP2PDocumentsOptions],
) ([]string, error) {
	args := []string{"client", "p2p", "document", "list"}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}
	var docIDs []string
	if err := json.Unmarshal(data, &docIDs); err != nil {
		return nil, err
	}
	return docIDs, nil
}

func (w *Wrapper) SyncDocuments(
	ctx context.Context,
	collectionName string,
	docIDs []string,
	opts ...options.Enumerable[options.SyncDocumentsOptions],
) error {
	args := []string{"client", "p2p", "document", "sync"}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline {
		args = append(args, "--timeout", time.Until(deadline).String())
	}

	args = append(args, collectionName)
	args = append(args, docIDs...)

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) SyncCollectionVersions(
	ctx context.Context,
	versionIDs []string,
	opts ...options.Enumerable[options.SyncCollectionVersionsOptions],
) error {
	args := []string{"client", "p2p", "collection", "sync-versions"}

	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline {
		args = append(args, "--timeout", time.Until(deadline).String())
	}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	args = append(args, versionIDs...)

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) SyncBranchableCollection(
	ctx context.Context,
	collectionID string,
	opts ...options.Enumerable[options.SyncBranchableCollectionOptions],
) error {
	args := []string{"client", "p2p", "collection", "sync-branchable", collectionID}

	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline {
		args = append(args, "--timeout", time.Until(deadline).String())
	}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) BasicImport(ctx context.Context, filepath string) error {
	args := []string{"client", "backup", "import"}
	args = append(args, filepath)

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) BasicExport(
	ctx context.Context,
	filepath string,
	opts ...options.Enumerable[options.BasicExportOptions],
) error {
	args := []string{"client", "backup", "export"}

	opt := utils.NewOptions(opts...)
	if len(opt.Collections) > 0 {
		args = append(args, "--collections", strings.Join(opt.Collections, ","))
	}
	if opt.Format != "" {
		args = append(args, "--format", opt.Format)
	}
	if opt.Pretty {
		args = append(args, "--pretty")
	}
	args = append(args, filepath)

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) ListActions(
	ctx context.Context,
	opts ...options.Enumerable[options.ListActionsOptions],
) ([]client.ActionExecution, error) {
	args := []string{"client", "action", "list"}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}

	var info []client.ActionExecution
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, err
	}
	return info, nil
}

func (w *Wrapper) AddCollection(
	ctx context.Context,
	sdl string,
	opts ...options.Enumerable[options.AddCollectionOptions],
) ([]client.CollectionVersion, error) {
	args := []string{"client", "collection", "add"}
	args = append(args, sdl)

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}
	var cols []client.CollectionVersion
	if err := json.Unmarshal(data, &cols); err != nil {
		return nil, err
	}
	return cols, nil
}

func (w *Wrapper) PatchCollection(
	ctx context.Context,
	patch string,
	migration immutable.Option[model.Lens],
	opts ...options.Enumerable[options.PatchCollectionOptions],
) error {
	args := []string{"client", "collection", "patch"}
	args = append(args, patch)

	if migration.HasValue() {
		lenses, err := json.Marshal(migration.Value())
		if err != nil {
			return err
		}
		args = append(args, string(lenses))
	}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) DeleteCollection(
	ctx context.Context,
	names []string,
	opts ...options.Enumerable[options.DeleteCollectionOptions],
) error {
	args := []string{"client", "collection", "delete"}

	opt := utils.NewOptions(opts...)
	if opt.ActiveOnly {
		args = append(args, "--active-only")
	}
	args = append(args, "--collection-name", strings.Join(names, ","))
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) SetActiveCollectionVersion(
	ctx context.Context,
	collectionVersionID string,
	opts ...options.Enumerable[options.SetActiveCollectionVersionOptions],
) error {
	args := []string{"client", "collection", "set-active"}
	args = append(args, collectionVersionID)

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) AddView(
	ctx context.Context,
	query string,
	sdl string,
	opts ...options.Enumerable[options.AddViewOptions],
) ([]client.CollectionVersion, error) {
	opt := utils.NewOptions(opts...)

	args := []string{"client", "view", "add"}
	args = append(args, "--query", query)
	args = append(args, "--sdl", sdl)

	if opt.TransformCID.HasValue() {
		args = append(args, "--lens-cid", opt.TransformCID.Value())
	}

	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}
	var defs []client.CollectionVersion
	if err := json.Unmarshal(data, &defs); err != nil {
		return nil, err
	}
	return defs, nil
}

func (w *Wrapper) RefreshViews(ctx context.Context, opts ...options.Enumerable[options.RefreshViewsOptions]) error {
	args := []string{"client", "view", "refresh"}
	opt := utils.NewOptions(opts...)
	if opt.CollectionName.HasValue() {
		args = append(args, "--collection-name", opt.CollectionName.Value())
	}
	if opt.VersionID.HasValue() {
		args = append(args, "--version-id", opt.VersionID.Value())
	}
	if opt.CollectionID.HasValue() {
		args = append(args, "--collection-id", opt.CollectionID.Value())
	}
	if opt.GetInactive.HasValue() {
		args = append(args, "--get-inactive", strconv.FormatBool(opt.GetInactive.Value()))
	}

	args = appendIdentityArg(args, opt.GetIdentity())

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) ListViewStatus(
	ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions],
) ([]client.ViewStatus, error) {
	args := []string{"client", "view", "status"}
	opt := utils.NewOptions(opts...)
	args = appendViewSelectorArgs(args, opt)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}
	var statuses []client.ViewStatus
	if err := json.Unmarshal(data, &statuses); err != nil {
		return nil, err
	}
	return statuses, nil
}

func (w *Wrapper) RepairViews(ctx context.Context, opts ...options.Enumerable[options.ViewOptions]) error {
	args := []string{"client", "view", "repair"}
	opt := utils.NewOptions(opts...)
	args = appendViewSelectorArgs(args, opt)
	args = appendIdentityArg(args, opt.GetIdentity())
	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) FlushViews(ctx context.Context, opts ...options.Enumerable[options.ViewOptions]) error {
	args := []string{"client", "view", "flush"}
	opt := utils.NewOptions(opts...)
	args = appendViewSelectorArgs(args, opt)
	args = appendIdentityArg(args, opt.GetIdentity())
	_, err := w.cmd.execute(ctx, args)
	return err
}

func appendViewSelectorArgs(args []string, opt *options.ViewOptions) []string {
	if opt.CollectionName.HasValue() {
		args = append(args, "--collection-name", opt.CollectionName.Value())
	}
	if opt.VersionID.HasValue() {
		args = append(args, "--version-id", opt.VersionID.Value())
	}
	if opt.CollectionID.HasValue() {
		args = append(args, "--collection-id", opt.CollectionID.Value())
	}
	if opt.CollectionSetID.HasValue() {
		args = append(args, "--collection-set-id", opt.CollectionSetID.Value())
	}
	if opt.GetInactive.HasValue() {
		args = append(args, "--get-inactive", strconv.FormatBool(opt.GetInactive.Value()))
	}
	return args
}

func (w *Wrapper) SetMigration(
	ctx context.Context, config client.LensConfig, opts ...options.Enumerable[options.SetMigrationOptions],
) (string, error) {
	args := []string{"client", "lens", "set"}

	lenses, err := json.Marshal(config.Lens)
	if err != nil {
		return "", err
	}
	args = append(args, config.SourceCollectionVersionID)
	args = append(args, config.DestinationCollectionVersionID)
	args = append(args, string(lenses))

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return "", err
	}

	var lensID string
	if err := json.Unmarshal(data, &lensID); err != nil {
		return "", err
	}
	return lensID, nil
}

func (w *Wrapper) AddLens(
	ctx context.Context,
	lens model.Lens,
	opts ...options.Enumerable[options.AddLensOptions],
) (string, error) {
	args := []string{"client", "lens", "add"}

	lensJSON, err := json.Marshal(lens)
	if err != nil {
		return "", err
	}
	args = append(args, string(lensJSON))

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return "", err
	}

	var lensID string
	if err := json.Unmarshal(data, &lensID); err != nil {
		return "", err
	}
	return lensID, nil
}

func (w *Wrapper) ListLenses(
	ctx context.Context,
	opts ...options.Enumerable[options.ListLensesOptions],
) (map[string]model.Lens, error) {
	args := []string{"client", "lens", "list"}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}

	var lenses map[string]model.Lens
	if err := json.Unmarshal(data, &lenses); err != nil {
		return nil, err
	}
	return lenses, nil
}

func (w *Wrapper) GetCollectionByName(
	ctx context.Context,
	name client.CollectionName,
	opts ...options.Enumerable[options.GetCollectionByNameOptions],
) (client.Collection, error) {
	cols, err := w.GetCollections(ctx, options.GetCollections().SetCollectionName(name))
	if err != nil {
		return nil, err
	}

	// cols will always have length == 1 here
	return cols[0], nil
}

func (w *Wrapper) GetCollections(
	ctx context.Context,
	opts ...options.Enumerable[options.GetCollectionsOptions],
) ([]client.Collection, error) {
	txn, hadTxn := datastore.CtxTryGetClientTxn(ctx)

	args := []string{"client", "collection", "describe"}
	opt := utils.NewOptions(opts...)
	if opt.CollectionName.HasValue() {
		args = append(args, "--collection-name", opt.CollectionName.Value())
	}
	if opt.VersionID.HasValue() {
		args = append(args, "--version-id", opt.VersionID.Value())
	}
	if opt.CollectionID.HasValue() {
		args = append(args, "--collection-id", opt.CollectionID.Value())
	}
	if opt.GetInactive.HasValue() {
		args = append(args, "--get-inactive", strconv.FormatBool(opt.GetInactive.Value()))
	}
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}
	var colDesc []client.CollectionVersion
	if err := json.Unmarshal(data, &colDesc); err != nil {
		return nil, err
	}

	var txnOpt immutable.Option[client.Txn]
	if hadTxn {
		txnOpt = immutable.Some(txn)
	} else {
		txnOpt = immutable.None[client.Txn]()
	}

	cols := make([]client.Collection, len(colDesc))
	for i, v := range colDesc {
		cols[i] = &Collection{w.cmd, v, txnOpt}
	}
	return cols, err
}

func (w *Wrapper) ListIndexes(
	ctx context.Context,
	opts ...options.Enumerable[options.ListIndexesOptions],
) (map[client.CollectionName][]client.ListIndexesResult, error) {
	args := []string{"client", "index", "list"}

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}
	var indexes map[client.CollectionName][]client.ListIndexesResult
	if err := json.Unmarshal(data, &indexes); err != nil {
		return nil, err
	}
	return indexes, nil
}

func (w *Wrapper) ListAllEncryptedIndexes(
	ctx context.Context,
	opts ...options.Enumerable[options.ListAllEncryptedIndexesOptions],
) (map[client.CollectionName][]client.EncryptedIndexDescription, error) {
	args := []string{"client", "encrypted-index", "list"}
	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return nil, err
	}
	var indexes map[client.CollectionName][]client.EncryptedIndexDescription
	if err := json.Unmarshal(data, &indexes); err != nil {
		return nil, err
	}
	return indexes, nil
}

func (w *Wrapper) ExecRequest(
	ctx context.Context,
	query string,
	opts ...options.Enumerable[options.ExecRequestOptions],
) *client.RequestResult {
	args := []string{"client", "query"}
	args = append(args, query)

	result := &client.RequestResult{}
	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())
	if opt.OperationName.HasValue() {
		args = append(args, "--operation", opt.OperationName.Value())
	}
	if len(opt.Variables) > 0 {
		enc, err := json.Marshal(opt.Variables)
		if err != nil {
			result.GQL.Errors = append(result.GQL.Errors, err)
			return result
		}
		args = append(args, "--variables", string(enc))
	}

	stdOut, stdErr, err := w.cmd.executeStream(ctx, args)
	if err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
		return result
	}
	buffer := bufio.NewReader(stdOut)
	header, err := buffer.ReadString('\n')
	if err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
		return result
	}
	if header == cli.SUB_RESULTS_HEADER {
		result.Subscription = w.execRequestSubscription(buffer)
		return result
	}
	data, err := io.ReadAll(buffer)
	if err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
		return result
	}
	errData, err := io.ReadAll(stdErr)
	if err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
		return result
	}
	if len(errData) > 0 {
		result.GQL.Errors = append(result.GQL.Errors, fmt.Errorf("%s", errData))
		return result
	}

	if err = json.Unmarshal(data, &result.GQL); err != nil {
		result.GQL.Errors = append(result.GQL.Errors, err)
	}
	return result
}

func (w *Wrapper) execRequestSubscription(r io.Reader) chan client.GQLResult {
	resCh := make(chan client.GQLResult)
	go func() {
		dec := json.NewDecoder(r)
		defer close(resCh)

		for {
			var res client.GQLResult
			if err := dec.Decode(&res); err != nil {
				res.Errors = append(res.Errors, err)
			}
			resCh <- res
		}
	}()
	return resCh
}

func (w *Wrapper) NewTxn(readOnly bool) (client.Txn, error) {
	args := []string{"client", "tx", "new"}
	if readOnly {
		args = append(args, "--read-only")
	}

	data, err := w.cmd.execute(context.Background(), args)
	if err != nil {
		return nil, err
	}
	var res http.CreateTxResponse
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, err
	}
	tx, err := w.handler.Transaction(res.ID)
	if err != nil {
		return nil, err
	}
	return &Transaction{w, tx}, nil
}

func (w *Wrapper) Close() {
	w.serverCancel()
	w.httpServer.Close()
	w.handler.Close()
	_ = w.node.Close(context.Background())
}

func (w *Wrapper) Events() event.Bus {
	return w.node.DB.Events()
}

func (w *Wrapper) MaxTxnRetries() int {
	return w.node.DB.MaxTxnRetries()
}

func (w *Wrapper) PrintDump(ctx context.Context) error {
	args := []string{"dump"}

	_, err := w.cmd.execute(ctx, args)
	return err
}

func (w *Wrapper) Host() string {
	return w.httpServer.URL
}

func (w *Wrapper) GetNodeIdentity(ctx context.Context) (immutable.Option[identity.PublicRawIdentity], error) {
	args := []string{"client", "node-identity"}

	data, err := w.cmd.execute(ctx, args)
	if err != nil {
		return immutable.None[identity.PublicRawIdentity](), err
	}
	var res identity.PublicRawIdentity
	if err := json.Unmarshal(data, &res); err != nil {
		return immutable.None[identity.PublicRawIdentity](), err
	}
	return immutable.Some(res), nil
}

func (w *Wrapper) VerifySignature(
	ctx context.Context,
	cid string,
	pubKey crypto.PublicKey,
	opts ...options.Enumerable[options.VerifySignatureOptions],
) error {
	args := []string{"client", "block", "verify-signature"}

	opt := utils.NewOptions(opts...)
	args = appendIdentityArg(args, opt.GetIdentity())

	args = append(args, "--type", string(pubKey.Type()))
	args = append(args, pubKey.String(), cid)

	_, err := w.cmd.execute(ctx, args)
	return err
}
