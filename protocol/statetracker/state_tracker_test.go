package statetracker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	zerologlog "github.com/rs/zerolog/log"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/lavanet/lava/v5/protocol/lavasession"
	updaters "github.com/lavanet/lava/v5/protocol/statetracker/updaters"
	"github.com/lavanet/lava/v5/utils/rand"
	spectypes "github.com/lavanet/lava/v5/x/spec/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const testLavaAverageBlockTime = 15000 // milliseconds

// the answers a Lava node (or a proxy in front of it) can give to a Spec query
type specAnswer int

const (
	answerNotFound       specAnswer = iota // what the x/spec keeper returns for an unknown chain id
	answerEmptySuccess                     // no error, empty value: decodes into an empty spec
	answerNilSuccess                       // no error, nil response
	answerValid                            // the requested spec
	answerWrongIndex                       // no error, but a spec with another index
	answerZeroBlockTime                    // no error, requested index but AverageBlockTime == 0
	answerTransportError                   // the query itself failed
)

func specResponseFor(specId string, answer specAnswer) (*spectypes.QueryGetSpecResponse, error) {
	switch answer {
	case answerNotFound:
		return nil, status.Error(codes.InvalidArgument, "not found: invalid request")
	case answerEmptySuccess:
		return &spectypes.QueryGetSpecResponse{}, nil
	case answerNilSuccess:
		return nil, nil //nolint:nilnil // deliberately the broken answer under test
	case answerValid:
		return &spectypes.QueryGetSpecResponse{Spec: spectypes.Spec{Index: specId, AverageBlockTime: testLavaAverageBlockTime}}, nil
	case answerWrongIndex:
		return &spectypes.QueryGetSpecResponse{Spec: spectypes.Spec{Index: specId + "X", AverageBlockTime: testLavaAverageBlockTime}}, nil
	case answerZeroBlockTime:
		return &spectypes.QueryGetSpecResponse{Spec: spectypes.Spec{Index: specId}}, nil
	default:
		return nil, errors.New("connection refused")
	}
}

// fakeSpecQueryClient answers Spec queries per spec id; the answers slice is indexed by the call number,
// the last answer repeats.
type fakeSpecQueryClient struct {
	spectypes.QueryClient // only Spec is implemented
	answers               map[string][]specAnswer
	lock                  sync.Mutex
	calls                 map[string]int
}

func newFakeSpecQueryClient(answers map[string][]specAnswer) *fakeSpecQueryClient {
	return &fakeSpecQueryClient{answers: answers, calls: map[string]int{}}
}

func (f *fakeSpecQueryClient) nextAnswer(specId string) specAnswer {
	f.lock.Lock()
	defer f.lock.Unlock()
	call := f.calls[specId]
	f.calls[specId]++
	answers, ok := f.answers[specId]
	if !ok || len(answers) == 0 {
		return answerNotFound
	}
	if call >= len(answers) {
		call = len(answers) - 1
	}
	return answers[call]
}

func (f *fakeSpecQueryClient) Spec(ctx context.Context, in *spectypes.QueryGetSpecRequest, opts ...grpc.CallOption) (*spectypes.QueryGetSpecResponse, error) {
	return specResponseFor(in.ChainID, f.nextAnswer(in.ChainID))
}

func (f *fakeSpecQueryClient) callsFor(specId string) int {
	f.lock.Lock()
	defer f.lock.Unlock()
	return f.calls[specId]
}

// lavaSpecName is a package level variable, every test that touches it must reset it
func resetLavaSpecName(t *testing.T, value string) {
	lavaSpecName = value
	t.Cleanup(func() { lavaSpecName = "" })
}

func TestGetLavaSpecWithRetry(t *testing.T) {
	tests := []struct {
		name              string
		initialSpecName   string
		answers           map[string][]specAnswer
		expectErr         bool
		expectErrContains string
		expectedSpec      string
		expectedSpecName  string
		expectedCalls     map[string]int
	}{
		{
			// the start panic: the LAV1 query comes back without an error but with an empty spec
			name:             "LAV1 empty success, LAVA valid",
			answers:          map[string][]specAnswer{TESTNET_SPEC: {answerEmptySuccess}, MAINNET_SPEC: {answerValid}},
			expectedSpec:     MAINNET_SPEC,
			expectedSpecName: MAINNET_SPEC,
			expectedCalls:    map[string]int{TESTNET_SPEC: 1, MAINNET_SPEC: 1},
		},
		{
			name:             "LAV1 nil success, LAVA valid",
			answers:          map[string][]specAnswer{TESTNET_SPEC: {answerNilSuccess}, MAINNET_SPEC: {answerValid}},
			expectedSpec:     MAINNET_SPEC,
			expectedSpecName: MAINNET_SPEC,
		},
		{
			name:             "LAV1 wrong spec index, LAVA valid",
			answers:          map[string][]specAnswer{TESTNET_SPEC: {answerWrongIndex}, MAINNET_SPEC: {answerValid}},
			expectedSpec:     MAINNET_SPEC,
			expectedSpecName: MAINNET_SPEC,
		},
		{
			name:             "LAV1 zero average block time, LAVA valid",
			answers:          map[string][]specAnswer{TESTNET_SPEC: {answerZeroBlockTime}, MAINNET_SPEC: {answerValid}},
			expectedSpec:     MAINNET_SPEC,
			expectedSpecName: MAINNET_SPEC,
		},
		{
			name:             "LAV1 not found, LAVA valid",
			answers:          map[string][]specAnswer{TESTNET_SPEC: {answerNotFound}, MAINNET_SPEC: {answerValid}},
			expectedSpec:     MAINNET_SPEC,
			expectedSpecName: MAINNET_SPEC,
			expectedCalls:    map[string]int{TESTNET_SPEC: 1, MAINNET_SPEC: 1},
		},
		{
			name:             "LAV1 valid (testnet node) is still chosen first",
			answers:          map[string][]specAnswer{TESTNET_SPEC: {answerValid}, MAINNET_SPEC: {answerValid}},
			expectedSpec:     TESTNET_SPEC,
			expectedSpecName: TESTNET_SPEC,
			expectedCalls:    map[string]int{TESTNET_SPEC: 1, MAINNET_SPEC: 0},
		},
		{
			name:             "first attempt invalid, valid on retry",
			answers:          map[string][]specAnswer{TESTNET_SPEC: {answerEmptySuccess}, MAINNET_SPEC: {answerEmptySuccess, answerTransportError, answerValid}},
			expectedSpec:     MAINNET_SPEC,
			expectedSpecName: MAINNET_SPEC,
			expectedCalls:    map[string]int{TESTNET_SPEC: 3, MAINNET_SPEC: 3},
		},
		{
			name:          "both invalid, error after retries",
			answers:       map[string][]specAnswer{TESTNET_SPEC: {answerEmptySuccess}, MAINNET_SPEC: {answerEmptySuccess}},
			expectErr:     true,
			expectedCalls: map[string]int{TESTNET_SPEC: updaters.BlockResultRetry, MAINNET_SPEC: updaters.BlockResultRetry},
		},
		{
			name:          "both fail, error after retries",
			answers:       map[string][]specAnswer{TESTNET_SPEC: {answerNotFound}, MAINNET_SPEC: {answerTransportError}},
			expectErr:     true,
			expectedCalls: map[string]int{TESTNET_SPEC: updaters.BlockResultRetry, MAINNET_SPEC: updaters.BlockResultRetry},
		},
		{
			name:             "spec name already set, invalid answer then valid",
			initialSpecName:  MAINNET_SPEC,
			answers:          map[string][]specAnswer{TESTNET_SPEC: {answerValid}, MAINNET_SPEC: {answerEmptySuccess, answerValid}},
			expectedSpec:     MAINNET_SPEC,
			expectedSpecName: MAINNET_SPEC,
			expectedCalls:    map[string]int{TESTNET_SPEC: 0, MAINNET_SPEC: 2},
		},
		{
			name:              "spec name already set, always invalid",
			initialSpecName:   MAINNET_SPEC,
			answers:           map[string][]specAnswer{TESTNET_SPEC: {answerValid}, MAINNET_SPEC: {answerEmptySuccess}},
			expectErr:         true,
			expectedSpecName:  MAINNET_SPEC,
			expectedCalls:     map[string]int{TESTNET_SPEC: 0, MAINNET_SPEC: updaters.BlockResultRetry},
			expectErrContains: "no valid Lava spec found for " + MAINNET_SPEC,
		},
		{
			name:             "spec name already set, wrong index then valid",
			initialSpecName:  MAINNET_SPEC,
			answers:          map[string][]specAnswer{TESTNET_SPEC: {answerValid}, MAINNET_SPEC: {answerWrongIndex, answerValid}},
			expectedSpec:     MAINNET_SPEC,
			expectedSpecName: MAINNET_SPEC,
			expectedCalls:    map[string]int{TESTNET_SPEC: 0, MAINNET_SPEC: 2},
		},
		{
			name:             "spec name already set, transport error then valid",
			initialSpecName:  MAINNET_SPEC,
			answers:          map[string][]specAnswer{TESTNET_SPEC: {answerValid}, MAINNET_SPEC: {answerTransportError, answerValid}},
			expectedSpec:     MAINNET_SPEC,
			expectedSpecName: MAINNET_SPEC,
			expectedCalls:    map[string]int{TESTNET_SPEC: 0, MAINNET_SPEC: 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetLavaSpecName(t, tt.initialSpecName)
			specQueryClient := newFakeSpecQueryClient(tt.answers)

			specResponse, err := GetLavaSpecWithRetry(context.Background(), specQueryClient)
			if tt.expectErr {
				require.Error(t, err)
				require.Nil(t, specResponse)
				if tt.expectErrContains != "" {
					require.ErrorContains(t, err, tt.expectErrContains)
				}
			} else {
				require.NoError(t, err)
				require.NotNil(t, specResponse)
				require.Equal(t, tt.expectedSpec, specResponse.Spec.Index)
				require.Positive(t, specResponse.Spec.AverageBlockTime)
			}
			require.Equal(t, tt.expectedSpecName, lavaSpecName)
			for specId, calls := range tt.expectedCalls {
				require.Equal(t, calls, specQueryClient.callsFor(specId), "calls for %s", specId)
			}
		})
	}
}

// fakeLavaNode is a minimal tendermint JSON-RPC server: it answers status, block_results and
// abci_query for the spec module, so the state tracker runs its real query stack
// (client.Context -> cometbft http client -> ABCI) against it.
type fakeLavaNode struct {
	t           *testing.T
	network     string
	latestBlock int64
	// raw JSON "result" of an abci_query Spec answer per spec id, see abciSpecResult
	specResults map[string]string
}

func abciSpecResult(t *testing.T, specId string, answer specAnswer) string {
	switch answer {
	case answerNotFound:
		return `{"response":{"code":18,"log":"rpc error: code = InvalidArgument desc = not found: invalid request","info":"","index":"0","key":null,"value":null,"proofOps":null,"height":"100","codespace":"sdk"}}`
	case answerEmptySuccess:
		return `{"response":{"code":0,"log":"","info":"","index":"0","key":null,"value":null,"proofOps":null,"height":"100","codespace":""}}`
	case answerValid:
		resp, err := specResponseFor(specId, answerValid)
		require.NoError(t, err)
		value, err := resp.Marshal()
		require.NoError(t, err)
		return fmt.Sprintf(`{"response":{"code":0,"log":"","info":"","index":"0","key":null,"value":%q,"proofOps":null,"height":"100","codespace":""}}`, base64.StdEncoding.EncodeToString(value))
	default:
		t.Fatalf("unsupported abci answer %d", answer)
		return ""
	}
}

func (n *fakeLavaNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Path string `json:"path"`
			Data string `json:"data"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var result string
	switch request.Method {
	case "status":
		result = fmt.Sprintf(`{"node_info":{"protocol_version":{"p2p":"8","block":"11","app":"0"},"id":"0000000000000000000000000000000000000000","listen_addr":"","network":%q,"version":"0.37.5","channels":"","moniker":"fake","other":{"tx_index":"on","rpc_address":""}},"sync_info":{"latest_block_hash":"","latest_app_hash":"","latest_block_height":"%d","latest_block_time":"2026-12-23T00:00:00Z","earliest_block_hash":"","earliest_app_hash":"","earliest_block_height":"1","earliest_block_time":"2026-12-23T00:00:00Z","catching_up":false},"validator_info":{"address":"","pub_key":null,"voting_power":"0"}}`, n.network, n.latestBlock)
	case "block_results":
		result = fmt.Sprintf(`{"height":"%d"}`, n.latestBlock)
	case "abci_query":
		if request.Params.Path != "/lavanet.lava.spec.Query/Spec" {
			http.Error(w, "unexpected abci_query path "+request.Params.Path, http.StatusBadRequest)
			return
		}
		data, err := hex.DecodeString(request.Params.Data)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		specRequest := spectypes.QueryGetSpecRequest{}
		if err := specRequest.Unmarshal(data); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var ok bool
		result, ok = n.specResults[specRequest.ChainID]
		if !ok {
			result = abciSpecResult(n.t, specRequest.ChainID, answerNotFound)
		}
	default:
		http.Error(w, "unexpected method "+request.Method, http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, result)
}

func newFakeLavaNodeClientCtx(t *testing.T, node *fakeLavaNode) client.Context {
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	rpcClient, err := rpchttp.New(server.URL, "/websocket")
	require.NoError(t, err)
	return client.Context{}.WithClient(rpcClient).WithNodeURI(server.URL).WithChainID(node.network)
}

// TestSpecQueryOverABCI shows how the answers of a node reach GetLavaSpecWithRetry: only a JSON-RPC
// error or a non-zero ABCI code become a Go error, an answer with code 0 and no value decodes into an
// empty spec with a nil error.
func TestSpecQueryOverABCI(t *testing.T) {
	tests := []struct {
		name      string
		result    string
		expectErr bool
	}{
		{name: "not found (code 18)", result: abciSpecResult(t, TESTNET_SPEC, answerNotFound), expectErr: true},
		{name: "code 0 without value", result: abciSpecResult(t, TESTNET_SPEC, answerEmptySuccess)},
		{name: "empty response object", result: `{"response":{}}`},
		{name: "empty result", result: `{}`},
		{name: "null result", result: `null`},
		{name: "result of another method", result: `{"node_info":{"network":"lava-mainnet-1"},"sync_info":{"latest_block_height":"100"}}`},
		{name: "valid spec", result: abciSpecResult(t, TESTNET_SPEC, answerValid)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := &fakeLavaNode{t: t, network: "lava-mainnet-1", latestBlock: 100, specResults: map[string]string{TESTNET_SPEC: tt.result}}
			specQueryClient := spectypes.NewQueryClient(newFakeLavaNodeClientCtx(t, node))
			specResponse, err := specQueryClient.Spec(context.Background(), &spectypes.QueryGetSpecRequest{ChainID: TESTNET_SPEC})
			if tt.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, specResponse)
			if tt.name == "valid spec" {
				require.Equal(t, TESTNET_SPEC, specResponse.Spec.Index)
				return
			}
			// the dangerous case: no error, but nothing usable in the spec
			require.Empty(t, specResponse.Spec.Index)
			require.Zero(t, specResponse.Spec.AverageBlockTime)
		})
	}
}

type fakeLavaChainFetcher struct {
	latestBlock int64
	fetchErr    error
}

func (f *fakeLavaChainFetcher) FetchLatestBlockNum(ctx context.Context) (int64, error) {
	if f.fetchErr != nil {
		return 0, f.fetchErr
	}
	return f.latestBlock, nil
}

func (f *fakeLavaChainFetcher) FetchBlockHashByNum(ctx context.Context, blockNum int64) (string, error) {
	if f.fetchErr != nil {
		return "", f.fetchErr
	}
	return fmt.Sprintf("hash-%d", blockNum), nil
}

func (f *fakeLavaChainFetcher) FetchEndpoint() lavasession.RPCProviderEndpoint {
	return lavasession.RPCProviderEndpoint{ChainID: MAINNET_SPEC}
}

func (f *fakeLavaChainFetcher) CustomMessage(ctx context.Context, path string, data []byte, connectionType string, apiName string) ([]byte, error) {
	return nil, errors.New("not supported")
}

// TestNewStateTrackerLavaSpec runs the state tracker start path against a fake lava-mainnet-1 node.
// A spec query that yields no valid Lava spec at all ends in LavaFormatFatal (process exit) as before,
// that path is covered on GetLavaSpecWithRetry in TestGetLavaSpecWithRetry.
func TestNewStateTrackerLavaSpec(t *testing.T) {
	rand.InitRandomSeed()
	tests := []struct {
		name                string
		specAnswers         map[string]specAnswer
		fetchErr            error
		expectedSpec        string
		expectedLatestBlock int64
	}{
		{
			// before the fix this panicked with a nil pointer dereference in NewStateTracker
			name:                "LAV1 empty success, LAVA valid",
			specAnswers:         map[string]specAnswer{TESTNET_SPEC: answerEmptySuccess, MAINNET_SPEC: answerValid},
			expectedSpec:        MAINNET_SPEC,
			expectedLatestBlock: 100,
		},
		{
			// the regular mainnet node answer, unchanged by the fix
			name:                "LAV1 not found, LAVA valid",
			specAnswers:         map[string]specAnswer{TESTNET_SPEC: answerNotFound, MAINNET_SPEC: answerValid},
			expectedSpec:        MAINNET_SPEC,
			expectedLatestBlock: 100,
		},
		{
			// unchanged by the fix: the StartAndServe error is not acted on, the tracker is still returned
			name:                "lava chain tracker initial fetch fails",
			specAnswers:         map[string]specAnswer{TESTNET_SPEC: answerNotFound, MAINNET_SPEC: answerValid},
			fetchErr:            errors.New("node unreachable"),
			expectedSpec:        MAINNET_SPEC,
			expectedLatestBlock: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetLavaSpecName(t, "")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			specResults := map[string]string{}
			for specId, answer := range tt.specAnswers {
				specResults[specId] = abciSpecResult(t, specId, answer)
			}
			node := &fakeLavaNode{t: t, network: "lava-mainnet-1", latestBlock: 100, specResults: specResults}
			clientCtx := newFakeLavaNodeClientCtx(t, node)
			txFactory := tx.Factory{}.WithChainID(node.network)
			stateQuery := updaters.NewStateQuery(ctx, updaters.NewStateQueryAccessInst(clientCtx))
			chainFetcher := &fakeLavaChainFetcher{latestBlock: node.latestBlock, fetchErr: tt.fetchErr}

			stateTracker, err := NewStateTracker(ctx, txFactory, stateQuery, chainFetcher, func(time.Time) {})
			require.NoError(t, err)
			require.NotNil(t, stateTracker)
			require.Equal(t, tt.expectedSpec, lavaSpecName)
			require.Equal(t, time.Duration(testLavaAverageBlockTime)*time.Millisecond, stateTracker.GetAverageBlockTime())
			require.Equal(t, tt.expectedLatestBlock, stateTracker.LatestBlock())
		})
	}
}

func TestGetLavaSpecWithRetry_LogsEachRejectedSpecOnce(t *testing.T) {
	resetLavaSpecName(t, "")
	var logs bytes.Buffer
	originalLogger := zerologlog.Logger
	zerologlog.Logger = zerolog.New(&logs)
	t.Cleanup(func() { zerologlog.Logger = originalLogger })

	// both ids keep returning empty answers, so every attempt is rejected
	specQueryClient := newFakeSpecQueryClient(map[string][]specAnswer{
		TESTNET_SPEC: {answerEmptySuccess},
		MAINNET_SPEC: {answerEmptySuccess},
	})
	_, err := GetLavaSpecWithRetry(context.Background(), specQueryClient)
	require.Error(t, err)
	require.Equal(t, updaters.BlockResultRetry, specQueryClient.callsFor(TESTNET_SPEC))
	// one warning per spec id, not one per retry
	require.Equal(t, 2, strings.Count(logs.String(), "Ignoring invalid Lava spec response"), logs.String())
}
