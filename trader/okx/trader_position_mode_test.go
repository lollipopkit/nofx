package okx

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"

	"nofx/trader/types"
)

func newTestOKXTraderWithPositionMode(rt *recordingTransport, positionMode string) *OKXTrader {
	trader := newTestOKXTrader(rt, true)
	trader.positionMode = positionMode
	return trader
}

func TestOKXOpenLongOmitsPosSideInNetMode(t *testing.T) {
	rt := &recordingTransport{}
	trader := newTestOKXTraderWithPositionMode(rt, "net_mode")

	if _, err := trader.OpenLong("BTCUSDT", 0.1, 5); err != nil {
		t.Fatalf("OpenLong failed: %v", err)
	}

	orderRequests := rt.requestsForPath(okxOrderPath)
	if len(orderRequests) == 0 {
		t.Fatal("expected at least one order request")
	}
	if _, ok := orderRequests[len(orderRequests)-1].Body["posSide"]; ok {
		t.Fatalf("expected posSide to be omitted in net_mode, got %#v", orderRequests[len(orderRequests)-1].Body["posSide"])
	}
}

func TestOKXOpenLongIncludesPosSideInHedgeMode(t *testing.T) {
	rt := &recordingTransport{}
	trader := newTestOKXTraderWithPositionMode(rt, "long_short_mode")

	if _, err := trader.OpenLong("BTCUSDT", 0.1, 5); err != nil {
		t.Fatalf("OpenLong failed: %v", err)
	}

	orderRequests := rt.requestsForPath(okxOrderPath)
	lastOrder := orderRequests[len(orderRequests)-1]
	if lastOrder.Body["posSide"] != "long" {
		t.Fatalf("expected posSide=long in hedge mode, got %#v", lastOrder.Body["posSide"])
	}
}

func TestOKXOpenShortOmitsPosSideInNetMode(t *testing.T) {
	rt := &recordingTransport{}
	trader := newTestOKXTraderWithPositionMode(rt, "net_mode")

	if _, err := trader.OpenShort("BTCUSDT", 0.1, 5); err != nil {
		t.Fatalf("OpenShort failed: %v", err)
	}

	orderRequests := rt.requestsForPath(okxOrderPath)
	if _, ok := orderRequests[len(orderRequests)-1].Body["posSide"]; ok {
		t.Fatalf("expected posSide to be omitted in net_mode, got %#v", orderRequests[len(orderRequests)-1].Body["posSide"])
	}
}

func TestOKXSetStopLossOmitsPosSideInNetMode(t *testing.T) {
	rt := &recordingTransport{}
	trader := newTestOKXTraderWithPositionMode(rt, "net_mode")

	if err := trader.SetStopLoss("BTCUSDT", "LONG", 0.1, 90000); err != nil {
		t.Fatalf("SetStopLoss failed: %v", err)
	}

	algoRequests := rt.requestsForPath(okxAlgoOrderPath)
	if _, ok := algoRequests[0].Body["posSide"]; ok {
		t.Fatalf("expected posSide to be omitted in net_mode, got %#v", algoRequests[0].Body["posSide"])
	}
}

func TestOKXSetTakeProfitOmitsPosSideInNetMode(t *testing.T) {
	rt := &recordingTransport{}
	trader := newTestOKXTraderWithPositionMode(rt, "net_mode")

	if err := trader.SetTakeProfit("BTCUSDT", "LONG", 0.1, 100000); err != nil {
		t.Fatalf("SetTakeProfit failed: %v", err)
	}

	algoRequests := rt.requestsForPath(okxAlgoOrderPath)
	if _, ok := algoRequests[0].Body["posSide"]; ok {
		t.Fatalf("expected posSide to be omitted in net_mode, got %#v", algoRequests[0].Body["posSide"])
	}
}

func TestOKXPlaceLimitOrderOmitsPosSideInNetMode(t *testing.T) {
	rt := &recordingTransport{}
	trader := newTestOKXTraderWithPositionMode(rt, "net_mode")

	_, err := trader.PlaceLimitOrder(&types.LimitOrderRequest{
		Symbol:       "BTCUSDT",
		Side:         "BUY",
		PositionSide: "LONG",
		Price:        95000,
		Quantity:     0.1,
		Leverage:     3,
	})
	if err != nil {
		t.Fatalf("PlaceLimitOrder failed: %v", err)
	}

	orderRequests := rt.requestsForPath(okxOrderPath)
	if _, ok := orderRequests[0].Body["posSide"]; ok {
		t.Fatalf("expected posSide to be omitted in net_mode, got %#v", orderRequests[0].Body["posSide"])
	}
}

// positionsTransport serves a fixed GET /api/v5/account/positions response,
// used to test GetPositions' net_mode side inference from the sign of `pos`.
type positionsTransport struct {
	response string
}

func (pt *positionsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewBufferString(pt.response)),
	}, nil
}

func TestGetPositionsInfersSideFromSignInNetMode(t *testing.T) {
	pt := &positionsTransport{response: `{"code":"0","msg":"","data":[
		{"instId":"BTC-USDT-SWAP","posSide":"net","pos":"-10","avgPx":"90000","markPx":"91000","upl":"-10","lever":"5","liqPx":"0","mgnMode":"cross","cTime":"1","uTime":"1"},
		{"instId":"ETH-USDT-SWAP","posSide":"net","pos":"10","avgPx":"3000","markPx":"3100","upl":"10","lever":"5","liqPx":"0","mgnMode":"cross","cTime":"1","uTime":"1"}
	]}`}

	trader := &OKXTrader{
		positionMode:     "net_mode",
		httpClient:       &http.Client{Transport: pt},
		cacheDuration:    15 * time.Second,
		instrumentsCache: make(map[string]*OKXInstrument),
	}
	// Pre-seed instrument cache so getInstrument doesn't need a real network call.
	trader.instrumentsCache["BTC-USDT-SWAP"] = &OKXInstrument{InstID: "BTC-USDT-SWAP", CtVal: 0.01}
	trader.instrumentsCache["ETH-USDT-SWAP"] = &OKXInstrument{InstID: "ETH-USDT-SWAP", CtVal: 0.1}
	trader.instrumentsCacheTime = time.Now()

	positions, err := trader.GetPositions()
	if err != nil {
		t.Fatalf("GetPositions failed: %v", err)
	}
	if len(positions) != 2 {
		t.Fatalf("expected 2 positions, got %d", len(positions))
	}

	bySymbol := map[string]map[string]interface{}{}
	for _, p := range positions {
		bySymbol[p["symbol"].(string)] = p
	}

	if bySymbol["BTCUSDT"]["side"] != "short" {
		t.Fatalf("expected BTCUSDT (negative pos) to be short, got %#v", bySymbol["BTCUSDT"]["side"])
	}
	if bySymbol["ETHUSDT"]["side"] != "long" {
		t.Fatalf("expected ETHUSDT (positive pos) to be long, got %#v", bySymbol["ETHUSDT"]["side"])
	}
}
