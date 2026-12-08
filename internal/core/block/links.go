// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package coreblock

import (
	stderrors "errors"

	"github.com/fxamacker/cbor/v2"
	"github.com/ipfs/go-cid"
)

const dagCBORLinkTagNum = 42

var (
	errInvalidDAGCBORLink = stderrors.New("invalid DAG-CBOR IPLD link")
	errInvalidDeltaUnion  = stderrors.New("invalid block delta union")
)

// BlockLinks holds the structural links and block kind extracted from a raw DAG-CBOR
// block without decoding the delta payload.
type BlockLinks struct {
	IsField    bool
	Heads      []cid.Cid
	Links      []cid.Cid
	Encryption cid.Cid
	Signature  cid.Cid
}

// AllLinks returns Heads followed by Links as a single slice.
func (b BlockLinks) AllLinks() []cid.Cid {
	if len(b.Heads) == 0 {
		return b.Links
	}
	if len(b.Links) == 0 {
		return b.Heads
	}
	res := make([]cid.Cid, 0, len(b.Heads)+len(b.Links))
	res = append(res, b.Heads...)
	res = append(res, b.Links...)
	return res
}

// dagCBORLink unmarshals an IPLD DAG-CBOR link: CBOR tag 42 wrapping a byte string
// prefixed with the 0x00 multibase identity byte followed by raw CID bytes.
type dagCBORLink cid.Cid

func (l *dagCBORLink) UnmarshalCBOR(data []byte) error {
	var tag cbor.Tag
	if err := cbor.Unmarshal(data, &tag); err != nil {
		return err
	}
	if tag.Number != dagCBORLinkTagNum {
		return errInvalidDAGCBORLink
	}
	raw, ok := tag.Content.([]byte)
	if !ok || len(raw) < 2 || raw[0] != 0x00 {
		return errInvalidDAGCBORLink
	}
	c, err := cid.Cast(raw[1:])
	if err != nil {
		return err
	}
	*l = dagCBORLink(c)
	return nil
}

// blockDeltaKind inspects only the keyed-union discriminator of Block.Delta without
// decoding the delta body.
type blockDeltaKind struct {
	seen    bool
	isField bool
}

func (k *blockDeltaKind) UnmarshalCBOR(data []byte) error {
	var m map[string]cbor.RawMessage
	if err := cbor.Unmarshal(data, &m); err != nil {
		return err
	}
	if len(m) != 1 {
		return errInvalidDeltaUnion
	}
	for key := range m {
		k.isField = key != "composite" && key != "collection"
	}
	k.seen = true
	return nil
}

type rawDAGLink struct {
	Link dagCBORLink `cbor:"link"`
}

type rawBlockLinks struct {
	Delta      blockDeltaKind `cbor:"delta"`
	Heads      []dagCBORLink  `cbor:"heads"`
	Links      []rawDAGLink   `cbor:"links"`
	Encryption *dagCBORLink   `cbor:"encryption"`
	Signature  *dagCBORLink   `cbor:"signature"`
}

// ExtractLinks decodes only the structural links and delta kind from a DAG-CBOR encoded Block,
// bypassing go-ipld-prime/bindnode schema reflection and delta payload decoding.
func ExtractLinks(raw []byte) (BlockLinks, error) {
	var r rawBlockLinks
	if err := cbor.Unmarshal(raw, &r); err != nil {
		return BlockLinks{}, NewErrUnmarshallingBlock(err)
	}
	if !r.Delta.seen {
		return BlockLinks{}, NewErrUnmarshallingBlock(errInvalidDeltaUnion)
	}

	out := BlockLinks{IsField: r.Delta.isField}
	if len(r.Heads) > 0 {
		out.Heads = make([]cid.Cid, len(r.Heads))
		for i, h := range r.Heads {
			out.Heads[i] = cid.Cid(h)
		}
	}
	if len(r.Links) > 0 {
		out.Links = make([]cid.Cid, len(r.Links))
		for i, l := range r.Links {
			out.Links[i] = cid.Cid(l.Link)
		}
	}
	if r.Encryption != nil {
		out.Encryption = cid.Cid(*r.Encryption)
	}
	if r.Signature != nil {
		out.Signature = cid.Cid(*r.Signature)
	}
	return out, nil
}
