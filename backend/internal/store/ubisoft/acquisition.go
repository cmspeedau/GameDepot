// Package ubisoft is the Ubisoft Connect storefront adapter.
//
// acquisition.go drives the demux-based acquisition flow: authenticate, list owned
// games, mint download credentials and signed CDN URLs, then fetch the install
// manifest and its slices. It mirrors the vendored reference implementation.
package ubisoft

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/cmspeedau/gamedepot/internal/proto/downloadservicepb"
	"github.com/cmspeedau/gamedepot/internal/proto/ownershippb"
)

// UbisoftOwnedGame is the normalised per-game facts from the ownership init reply.
type UbisoftOwnedGame struct {
	ProductID      uint32
	DownloadID     uint32
	LatestManifest string // 40 hex upper, or ""
	BranchID       uint32
	Configuration  string
	Title          string
	SpaceID        string
	Launches       []UbisoftLaunchDocument
	Owned          bool
}

// UbisoftDownloadCredentials unlock download_service.
type UbisoftDownloadCredentials struct {
	BranchID       uint32
	Expiration     uint64
	Signature      string
	OwnershipToken string
}

// UbisoftAcquisitionClient turns an account ticket into signed CDN URLs.
type UbisoftAcquisitionClient struct {
	client          *DemuxClient
	ownershipConnID int
}

// ConnectUbisoft opens the demux socket and authenticates with a Ubi_v1 ticket.
func ConnectUbisoft(ctx context.Context, ubiTicket string, insecure bool) (*UbisoftAcquisitionClient, error) {
	client := NewDemuxClient()
	if err := client.Connect(ctx, ubiTicket, insecure); err != nil {
		return nil, err
	}
	connID, err := client.OpenConnection(ctx, ServiceOwnership, func() proto.Message {
		return &ownershippb.Downstream{}
	})
	if err != nil {
		client.Destroy()
		return nil, err
	}
	return &UbisoftAcquisitionClient{client: client, ownershipConnID: connID}, nil
}

func (a *UbisoftAcquisitionClient) Destroy() {
	if a.client != nil {
		a.client.Destroy()
	}
}

// ListOwnedGames initialises the ownership service and returns the account's games.
func (a *UbisoftAcquisitionClient) ListOwnedGames(ctx context.Context) ([]UbisoftOwnedGame, error) {
	ga := uint32(7)
	fs := false
	upstream := &ownershippb.Upstream{
		Request: &ownershippb.Req{
			InitializeReq: &ownershippb.InitializeReq{
				ProtoVersion: &ga,
				UseStaging:   &fs,
			},
		},
	}
	// fix: GetAssociations is *bool
	_ = upstream
	upstream = &ownershippb.Upstream{
		Request: &ownershippb.Req{
			InitializeReq: &ownershippb.InitializeReq{
				GetAssociations: boolPtr(true),
				ProtoVersion:    uint32Ptr(7),
				UseStaging:      boolPtr(false),
			},
		},
	}
	rsp, err := a.client.ServiceRequest(ctx, a.ownershipConnID, upstream)
	if err != nil {
		return nil, err
	}
	orr := rsp.(*ownershippb.Rsp)
	init := orr.GetInitializeRsp()
	if init == nil || !init.GetSuccess() {
		return nil, fmt.Errorf("ubisoft: ownership service refused initialisation")
	}
	og := init.GetOwnedGames()
	if og == nil {
		return nil, fmt.Errorf("ubisoft: ownership initialisation returned no owned-games container")
	}
	out := make([]UbisoftOwnedGame, 0, len(og.GetOwnedGames()))
	for _, g := range og.GetOwnedGames() {
		config := g.GetConfiguration()
		title, launches := DeriveUbisoftLaunches(config)
		manifest := strings.ToUpper(strings.TrimSpace(g.GetLatestManifest()))
		if len(manifest) != 40 {
			manifest = ""
		}
		// validate hex
		if manifest != "" {
			if _, err := hex.DecodeString(manifest); err != nil {
				manifest = ""
			}
		}
		downloadID := g.GetDownloadId()
		if downloadID == 0 {
			downloadID = g.GetProductId()
		}
		out = append(out, UbisoftOwnedGame{
			ProductID:      g.GetProductId(),
			DownloadID:     downloadID,
			LatestManifest: manifest,
			BranchID:       g.GetActiveBranchId(),
			Configuration:  config,
			Title:          title,
			SpaceID:        g.GetUbiservicesSpaceId(),
			Launches:       launches,
			Owned:          g.GetOwned(),
		})
	}
	return out, nil
}

func boolPtr(b bool) *bool       { return &b }
func uint32Ptr(v uint32) *uint32 { return &v }

// GetDownloadCredentials mints the signature + token that unlock download_service.
func (a *UbisoftAcquisitionClient) GetDownloadCredentials(ctx context.Context, productID uint32) (UbisoftDownloadCredentials, error) {
	// signOwnership
	pid := productID
	upstream := &ownershippb.Upstream{
		Request: &ownershippb.Req{
			SignOwnershipReq: &ownershippb.SignOwnershipReq{ProductId: &pid},
		},
	}
	rsp, err := a.client.ServiceRequest(ctx, a.ownershipConnID, upstream)
	if err != nil {
		return UbisoftDownloadCredentials{}, err
	}
	orr := rsp.(*ownershippb.Rsp)
	sign := orr.GetSignOwnershipRsp()
	if sign == nil || !sign.GetSuccess() || len(sign.GetSignature()) == 0 {
		return UbisoftDownloadCredentials{}, fmt.Errorf("ubisoft: refused to sign ownership for product %d", productID)
	}
	// ownershipToken
	upstream2 := &ownershippb.Upstream{
		Request: &ownershippb.Req{
			OwnershipTokenReq: &ownershippb.OwnershipTokenReq{ProductId: &pid},
		},
	}
	rsp2, err := a.client.ServiceRequest(ctx, a.ownershipConnID, upstream2)
	if err != nil {
		return UbisoftDownloadCredentials{}, err
	}
	orr2 := rsp2.(*ownershippb.Rsp)
	token := orr2.GetOwnershipTokenRsp()
	if token == nil || !token.GetSuccess() || token.GetToken() == "" {
		return UbisoftDownloadCredentials{}, fmt.Errorf("ubisoft: refused an ownership token for product %d", productID)
	}
	sig := string(sign.GetSignature())
	return UbisoftDownloadCredentials{
		BranchID:       sign.GetBranchId(),
		Expiration:     sign.GetExpiration(),
		Signature:      sig,
		OwnershipToken: token.GetToken(),
	}, nil
}

// UbisoftDownloadSession mints signed CDN URLs.
type UbisoftDownloadSession struct {
	client    *DemuxClient
	connID    int
	productID uint32
}

// OpenDownloads opens download_service and initialises it for one product.
func (a *UbisoftAcquisitionClient) OpenDownloads(ctx context.Context, productID uint32, creds UbisoftDownloadCredentials) (*UbisoftDownloadSession, error) {
	connID, err := a.client.OpenConnection(ctx, ServiceDownload, func() proto.Message {
		return &downloadservicepb.Downstream{}
	})
	if err != nil {
		return nil, err
	}
	pid := productID
	upstream := &downloadservicepb.Upstream{
		Request: &downloadservicepb.Req{
			InitializeReq: &downloadservicepb.InitializeReq{
				ProductId:      pid,
				BranchId:       creds.BranchID,
				Expiration:     creds.Expiration,
				Signature:      creds.Signature,
				OwnershipToken: creds.OwnershipToken,
				NetworkId:      "LIVE",
			},
		},
	}
	rsp, err := a.client.ServiceRequest(ctx, connID, upstream)
	if err != nil {
		return nil, err
	}
	drsp := rsp.(*downloadservicepb.Rsp)
	if init := drsp.GetInitializeRsp(); init == nil || !init.GetOk() {
		return nil, fmt.Errorf("ubisoft: download service refused initialisation for product %d", productID)
	}
	return &UbisoftDownloadSession{client: a.client, connID: connID, productID: productID}, nil
}

// MintUrlBatch mints signed URLs for many paths in one service request.
//
// Unlike MintUrls it does not fail because one path in the batch came back empty: the caller
// falls back to the per-slice candidate walk for just those. One bad path must not cost a
// hundred good ones, because the batch exists to keep the socket quiet.
func (s *UbisoftDownloadSession) MintUrlBatch(ctx context.Context, paths []string) ([][]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	upstream := &downloadservicepb.Upstream{
		Request: &downloadservicepb.Req{
			UrlReq: &downloadservicepb.UrlReq{
				UrlRequests: []*downloadservicepb.UrlReq_Request{
					{ProductId: s.productID, RelativeFilePath: paths},
				},
			},
		},
	}
	rsp, err := s.client.ServiceRequest(ctx, s.connID, upstream)
	if err != nil {
		return nil, err
	}
	drsp, ok := rsp.(*downloadservicepb.Rsp)
	if !ok {
		return nil, fmt.Errorf("ubisoft: download service answered with a %T", rsp)
	}
	urlRsp := drsp.GetUrlRsp()
	if urlRsp == nil {
		return nil, fmt.Errorf("ubisoft: url response missing")
	}
	return urlCandidatesPerPath(urlRsp, paths), nil
}

// batchMinter is the mint operation mintSliceUrls drives, so the batching and the recovery are
// testable without a live demux socket.
type batchMinter func(ctx context.Context, paths []string) ([][]string, error)

// mintSliceUrls mints every unique slice path in batches of size and returns them keyed by path.
//
// The demux socket is a single serialised request/response channel. Minting one path per slice
// cost 1854 round trips on a 3.4 GB title — most of a 42-minute run — until the service stopped
// answering at request 1810 and the whole acquisition was lost. Batching makes that ~19 requests,
// and a stalled batch is recoverable: reopen builds a fresh minter and the batch is asked again
// instead of ending the run.
func mintSliceUrls(ctx context.Context, mint batchMinter, paths []string, size int,
	reopen func(context.Context) (batchMinter, error)) (map[string][]string, error) {
	if size <= 0 {
		size = ubisoftMintBatch
	}
	out := make(map[string][]string, len(paths))
	requests := 0
	for start := 0; start < len(paths); start += size {
		end := start + size
		if end > len(paths) {
			end = len(paths)
		}
		batch := paths[start:end]
		got, err := mint(ctx, batch)
		if err != nil && errors.Is(err, ErrDemuxStalled) && reopen != nil {
			slog.WarnContext(ctx, "ubisoft download service stalled, re-opening and re-minting the batch",
				"batch_start", start, "batch_size", len(batch), "err", err)
			alt, rerr := reopen(ctx)
			if rerr != nil {
				return nil, fmt.Errorf("ubisoft: re-open after stalled mint at %d: %w", start, rerr)
			}
			mint = alt
			got, err = mint(ctx, batch)
		}
		if err != nil {
			return nil, fmt.Errorf("ubisoft: mint batch %d-%d: %w", start, end, err)
		}
		requests++
		for i, p := range batch {
			if i < len(got) && len(got[i]) > 0 {
				out[p] = got[i]
			}
		}
	}
	missing := len(paths) - len(out)
	slog.InfoContext(ctx, "ubisoft slice urls minted",
		"paths", len(paths), "minted", len(out), "missing", missing, "requests", requests)
	return out, nil
}

// ubisoftMintBatch is how many slice paths go in one download-service request. The socket
// serialises, so the count trades a larger reply against round trips: measured on Far Cry 3,
// 1717 unique paths cost 1854 requests at one per path and 18 at this size.
const ubisoftMintBatch = 100

// MintUrls returns, for each requested path, every download URL Ubisoft offered for it, in
// the order offered, and refuses a response that left any path without one.
//
// Two mistakes the live service exposed. The previous version read `downloadUrls[0]` of each
// response, while the predecessor indexed `downloadUrls[i]` positionally per path — so when the
// service answers with one response carrying one entry per path, every path after the first
// would have been handed the wrong object's URL. And it kept a single URL per path, discarding
// the mirrors in the same message, which turns one dead CDN host into a failed ingest instead of
// a retry against the next.
func (s *UbisoftDownloadSession) MintUrls(ctx context.Context, paths []string) ([][]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out, err := s.MintUrlBatch(ctx, paths)
	if err != nil {
		// one retry on stall
		time.Sleep(1500 * time.Millisecond)
		out, err = s.MintUrlBatch(ctx, paths)
		if err != nil {
			return nil, err
		}
	}
	for i := range out {
		if len(out[i]) == 0 {
			return nil, fmt.Errorf("ubisoft: no url returned for path %s", paths[i])
		}
	}
	return out, nil
}

// urlCandidatesPerPath maps a UrlRsp onto one list of URLs per requested path.
//
// Split out from the socket round trip so the mapping is testable: getting it wrong is
// silent, because a well-formed URL for the *wrong* object mints and returns 200 for a
// while, and a positional off-by-one looks identical to a dead mirror.
func urlCandidatesPerPath(urlRsp *downloadservicepb.UrlRsp, paths []string) [][]string {
	out := make([][]string, len(paths))
	if urlRsp == nil {
		return out
	}
	responses := urlRsp.GetUrlResponses()
	// One response carrying one entry per path is the shape the predecessor indexed as
	// downloadUrls[index]; one response per path is what a single-path request returns.
	if len(responses) == 1 && len(responses[0].GetDownloadUrls()) == len(paths) {
		for i, du := range responses[0].GetDownloadUrls() {
			out[i] = append(out[i], du.GetUrls()...)
		}
		return out
	}
	for i, ur := range responses {
		if i >= len(out) {
			break
		}
		for _, du := range ur.GetDownloadUrls() {
			out[i] = append(out[i], du.GetUrls()...)
		}
	}
	return out
}
