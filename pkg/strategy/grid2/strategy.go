package grid2

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"

	"github.com/c9s/bbgo/pkg/bbgo"
	"github.com/c9s/bbgo/pkg/core"
	"github.com/c9s/bbgo/pkg/exchange/retry"
	"github.com/c9s/bbgo/pkg/fixedpoint"
	"github.com/c9s/bbgo/pkg/strategy/grid2/grid2types"
	"github.com/c9s/bbgo/pkg/types"
	"github.com/c9s/bbgo/pkg/util"
	"github.com/c9s/bbgo/pkg/util/tradingutil"
)

const ID = "grid2"

const orderTag = "grid2"

var log = logrus.WithField("strategy", ID)

var maxNumberOfOrderTradesQueryTries = 10

func init() {
	// Register the pointer of the strategy struct,
	// so that bbgo knows what struct to be used to unmarshal the configs (YAML or JSON)
	// Note: built-in strategies need to imported manually in the bbgo cmd package.
	bbgo.RegisterStrategy(ID, &Strategy{})
}

type PrettyPins []grid2types.Pin

func (pp PrettyPins) String() string {
	var ss []string

	for _, p := range pp {
		price := fixedpoint.Value(p)
		ss = append(ss, price.String())
	}

	return fmt.Sprintf("%v", ss)
}

//go:generate mockgen -destination=mocks/order_executor.go -package=mocks . OrderExecutor
type OrderExecutor interface {
	SubmitOrders(ctx context.Context, submitOrders ...types.SubmitOrder) (types.OrderSlice, error)
	ClosePosition(ctx context.Context, percentage fixedpoint.Value, tags ...string) error
	GracefulCancel(ctx context.Context, orders ...types.Order) error
	ActiveMakerOrders() *bbgo.ActiveOrderBook
}

//go:generate callbackgen -type Strategy
type Strategy struct {
	Environment *bbgo.Environment

	// Market stores the configuration of the market, for example, VolumePrecision, PricePrecision, MinLotSize... etc
	// This field will be injected automatically since we defined the Symbol field.
	types.Market `json:"-"`

	// These fields will be filled from the config file (it translates YAML to JSON)
	Symbol string `json:"symbol"`

	// Enable controls whether this grid instance runs.
	// nil / omitted defaults to true. Set enable: false to keep the config in
	// bbgo.yaml but skip opening/recovering orders after restart so the
	// position can be handled manually (e.g. after a band break).
	// When disabled on start, existing open orders for the symbol are cancelled
	// so fills are not left without reverse-order management.
	Enable *bool `json:"enable,omitempty" yaml:"enable,omitempty"`

	// ProfitSpread is the fixed profit spread you want to submit the sell order
	// When ProfitSpread is enabled, the grid will shift up, e.g.,
	// If you opened a grid with the price range 10_000 to 20_000
	// With profit spread set to 3_000
	// The sell orders will be placed in the range 13_000 to 23_000
	// And the buy orders will be placed in the original price range 10_000 to 20_000
	ProfitSpread fixedpoint.Value `json:"profitSpread"`

	// GridNum is the grid number, how many orders you want to post on the orderbook.
	GridNum int64 `json:"gridNumber"`

	// BaseGridNum is an optional field used for base investment sell orders
	BaseGridNum int `json:"baseGridNumber,omitempty"`

	AutoRange *types.SimpleDuration `json:"autoRange"`

	UpperPrice fixedpoint.Value `json:"upperPrice"`

	LowerPrice fixedpoint.Value `json:"lowerPrice"`

	// Compound option is used for buying more inventory when
	// the profit is made by the filled sell order.
	Compound bool `json:"compound"`

	// EarnBase option is used for earning profit in base currency.
	// e.g. earn BTC in BTCUSDT and earn ETH in ETHUSDT
	// instead of earn USDT in BTCUSD
	EarnBase bool `json:"earnBase"`

	// QuantityOrAmount embeds the Quantity field and the Amount field
	// If you set up the Quantity field or the Amount field, you don't need to set the QuoteInvestment and BaseInvestment
	bbgo.QuantityOrAmount

	// If Quantity and Amount is not set, we can use the quote investment to calculate our quantity.
	QuoteInvestment fixedpoint.Value `json:"quoteInvestment"`

	// BaseInvestment is the total base quantity you want to place as the sell order.
	BaseInvestment fixedpoint.Value `json:"baseInvestment"`

	TriggerPrice fixedpoint.Value `json:"triggerPrice"`

	StopLossPrice   fixedpoint.Value `json:"stopLossPrice"`
	TakeProfitPrice fixedpoint.Value `json:"takeProfitPrice"`

	// TakeProfitRatio closes the whole grid when price moves this fraction from the open mid.
	// e.g. 0.02 = +2% from open mid (Hummingbot-style barrier exit). 0 disables.
	TakeProfitRatio fixedpoint.Value `json:"takeProfitRatio"`

	// MaxOpenOrders keeps only N nearest orders to mid on the book (0 = unlimited).
	// Inspired by Hummingbot grid_strike.max_open_orders.
	MaxOpenOrders int `json:"maxOpenOrders"`

	// ActivationBounds is a fraction of mid (e.g. 0.01 = 1%). Only place orders within mid±bounds.
	// Inspired by Hummingbot activation_bounds. 0 disables.
	ActivationBounds fixedpoint.Value `json:"activationBounds"`

	// MaxOrdersPerBatch limits how many orders are submitted per batch when opening the grid.
	// 0 = submit all at once. Inspired by Hummingbot max_orders_per_batch.
	MaxOrdersPerBatch int `json:"maxOrdersPerBatch"`

	// OrderFrequency is the pause between batches when MaxOrdersPerBatch > 0 (live only).
	OrderFrequency types.Duration `json:"orderFrequency"`

	// AutoBollinger sets upper/lower from Bollinger bands at start (Hummingbot bollingrid-like).
	AutoBollinger *AutoBollinger `json:"autoBollinger"`

	// QuantumAllocator adapts Hummingbot quantum_grid_allocator (single-symbol):
	// position-deviation intensity, buy/sell zone bias, optional BB/gridRange bounds.
	QuantumAllocator *QuantumAllocator `json:"quantumAllocator"`

	// LongOnly is an optional per-grid switch (default false = allow USDT-M naked shorts).
	// When true: sells need base inventory (buy first); flat/short books place buys only.
	// Spot already converts missing-base sells to buys; this opts futures into the same rule.
	LongOnly bool `json:"longOnly"`

	// ShortOnly is an optional per-grid switch (default false).
	// When true (downtrend): buys only cover an existing short — open sell first, then buy to flat.
	// Flat/long books place sells only (no naked long). Mutually exclusive with LongOnly.
	ShortOnly bool `json:"shortOnly"`

	// KeepOrdersWhenShutdown option is used for keeping the grid orders when shutting down bbgo
	KeepOrdersWhenShutdown bool `json:"keepOrdersWhenShutdown"`

	// RecoverOrdersWhenStart option is used for recovering grid orders.
	// When KeepOrdersWhenShutdown is true, this is forced on at startup: otherwise
	// openGrid would place a fresh book on top of leftover exchange orders.
	RecoverOrdersWhenStart bool `json:"recoverOrdersWhenStart"`

	// ClearOpenOrdersWhenStart
	// If this is set, when bbgo started, it will clear the open orders in the same market (by symbol)
	ClearOpenOrdersWhenStart bool `json:"clearOpenOrdersWhenStart"`

	ClearOpenOrdersIfMismatch bool `json:"clearOpenOrdersIfMismatch"`

	ClearDuplicatedPriceOpenOrders bool `json:"clearDuplicatedPriceOpenOrders"`

	// UseCancelAllOrdersApiWhenClose close all orders even though the orders don't belong to this strategy
	UseCancelAllOrdersApiWhenClose bool `json:"useCancelAllOrdersApiWhenClose"`

	// ResetPositionWhenStart resets the position when the strategy is started
	ResetPositionWhenStart bool `json:"resetPositionWhenStart"`

	// StopIfLessThanMinimalQuoteInvestment stops the strategy if the quote investment does not match
	StopIfLessThanMinimalQuoteInvestment bool `json:"stopIfLessThanMinimalQuoteInvestment"`

	OrderFillDelay types.Duration `json:"orderFillDelay"`

	// PrometheusLabels will be used as the base prometheus labels
	PrometheusLabels prometheus.Labels `json:"prometheusLabels"`

	mergedPrometheusLabels prometheus.Labels

	// OrderGroupID is the group ID used for the strategy instance for canceling orders
	OrderGroupID uint32 `json:"orderGroupID"`

	LogFields logrus.Fields `json:"logFields"`

	// FeeRate is used for calculating the minimal profit spread.
	// it makes sure that your grid configuration is profitable.
	FeeRate fixedpoint.Value `json:"feeRate"`

	SkipSpreadCheck             bool          `json:"skipSpreadCheck"`
	RecoverGridByScanningTrades bool          `json:"recoverGridByScanningTrades"`
	RecoverGridWithin           time.Duration `json:"recoverGridWithin"`

	EnableProfitFixer bool        `json:"enableProfitFixer"`
	FixProfitSince    *types.Time `json:"fixProfitSince"`

	// Leverage is the leverage for the grid
	Leverage fixedpoint.Value `json:"leverage"`

	// Debug enables the debug mode
	Debug bool `json:"debug"`

	// MakerOnly forces post-only grid orders so fills are maker.
	// Spot/margin: LIMIT_MAKER. Binance USDT-M / Coin-M: LIMIT with timeInForce=GTX.
	MakerOnly bool `json:"makerOnly"`

	GridProfitStats *GridProfitStats `persistence:"grid_profit_stats"`
	Position        *types.Position  `persistence:"position"`
	PersistenceTTL  types.Duration   `json:"persistenceTTL"`

	// ExchangeSession is an injection field
	ExchangeSession *bbgo.ExchangeSession

	grid              *grid2types.Grid
	session           *bbgo.ExchangeSession
	orderQueryService types.ExchangeOrderQueryService

	orderExecutor    OrderExecutor
	historicalTrades *core.TradeStore

	logger *logrus.Entry

	gridReadyCallbacks  []func()
	gridProfitCallbacks []func(stats *GridProfitStats, profit *GridProfit)
	gridClosedCallbacks []func()
	gridErrorCallbacks  []func(err error)

	// filledOrderIDMap is used to prevent processing the same order ID twice.
	filledOrderIDMap *types.SyncOrderMap

	// recovering is set while recover re-emits historical FILLED orders to place
	// reverse twin orders. Profit/Slack must be skipped: those fills were already
	// counted when they happened live (restart would otherwise inflate ArbitrageCount
	// and TotalQuoteProfit).
	recovering atomic.Bool

	// gridStopped is set by CloseGrid (take-profit / stop-loss / shutdown) so
	// recoverPeriodically does not rebuild the grid from historical fills and
	// re-open positions after an intentional close.
	gridStopped atomic.Bool

	// orderExchangeRealized accumulates Binance userTrades.realizedPnl (or WS "rp")
	// per order ID. Preferred for USDT-M Slack "已实现" because strategy Position
	// AverageCost drifts after restarts / incomplete tape.
	orderExchangeRealized map[uint64]fixedpoint.Value

	// orderPositionProfit accumulates Position/avg-cost realized PnL per order ID
	// (from TradeCollector OnProfit). Fallback when exchange realized PnL is missing.
	orderPositionProfit map[uint64]fixedpoint.Value

	// profitMu protects orderExchangeRealized / orderPositionProfit.
	// Must not share s.mu: recover holds s.mu while EmitFilled synchronously
	// re-enters processFilledOrder → takeOrder* (see recover.go).
	profitMu sync.Mutex

	// mu is used for locking the grid object field, avoid double grid opening
	mu sync.Mutex

	// writeMutex is used for locking the grid orders writing and cancelation
	writeMutex sync.Mutex

	tradingCtx, writeCtx context.Context
	cancelWrite          context.CancelFunc

	recoverC chan struct{}

	// takeProfitAnchor is the mid price when the grid was opened (for TakeProfitRatio).
	takeProfitAnchor fixedpoint.Value

	// quantumZoneState caches the last quantum allocation zone.
	quantumZoneState QuantumZone

	// pinSideLastFill blocks REARM/ORPHAN: same side+price must not be re-placed
	// until the twin opposite fill rearms it (or TTL expires for repair/openGrid).
	pinSideMu       sync.Mutex
	pinSideLastFill map[string]time.Time // key: "BUY|price" / "SELL|price"
	pinSideRearmTTL time.Duration        // repair/openGrid cooldown; 0 → default 3m

	// this ensures that bbgo.Sync to lock the object
	sync.Mutex
}

func (s *Strategy) ID() string {
	return ID
}

func (s *Strategy) Validate() error {
	if s.AutoRange == nil && s.AutoBollinger == nil && !s.hasQuantumRange() {
		if s.UpperPrice.IsZero() {
			return errors.New("upperPrice can not be zero, you forgot to set?")
		}

		if s.LowerPrice.IsZero() {
			return errors.New("lowerPrice can not be zero, you forgot to set?")
		}

		if s.UpperPrice.Compare(s.LowerPrice) <= 0 {
			return fmt.Errorf("upperPrice (%s) should not be less than or equal to lowerPrice (%s)", s.UpperPrice.String(), s.LowerPrice.String())
		}
	}

	if s.GridNum == 0 || s.GridNum == 1 {
		return fmt.Errorf("gridNum can not be zero or one")
	}

	if !s.SkipSpreadCheck && !s.UpperPrice.IsZero() && !s.LowerPrice.IsZero() {
		if err := s.checkSpread(); err != nil {
			return errors.Wrapf(err, "spread is too small, please try to reduce your gridNum or increase the price range (upperPrice and lowerPrice)")
		}
	}

	if !s.QuantityOrAmount.IsSet() && s.QuoteInvestment.IsZero() && s.BaseInvestment.IsZero() {
		return fmt.Errorf("either quantity, amount or quoteInvestment must be set")
	}

	if err := s.validateCoinM(); err != nil {
		return err
	}

	if s.LongOnly && s.ShortOnly {
		return fmt.Errorf("longOnly and shortOnly cannot both be true")
	}

	return nil
}

func (s *Strategy) Defaults() error {
	if s.LogFields == nil {
		s.LogFields = logrus.Fields{}
	}

	s.LogFields["symbol"] = s.Symbol
	s.LogFields["strategy"] = ID
	s.applyCoinMDefaults()
	return nil
}

// isEnabled reports whether this grid instance should trade.
// Missing enable field means enabled (backward compatible).
func (s *Strategy) isEnabled() bool {
	return s.Enable == nil || *s.Enable
}

// isGridPinOpenOrder reports whether an open order is a grid pin (LIMIT / LIMIT_MAKER).
// Binance USDT-M QueryOpenOrders also returns conditional/algo orders (TP/SL);
// those must not be cancelled when disabling or clearing the grid book.
func isGridPinOpenOrder(o types.Order) bool {
	switch o.Type {
	case types.OrderTypeLimit, types.OrderTypeLimitMaker:
		return true
	default:
		return false
	}
}

func filterGridPinOpenOrders(orders []types.Order) []types.Order {
	out := make([]types.Order, 0, len(orders))
	for _, o := range orders {
		if isGridPinOpenOrder(o) {
			out = append(out, o)
		}
	}
	return out
}

// isStrategyGridPinOpenOrder reports whether o is a LIMIT/LIMIT_MAKER pin that
// belongs to this strategy instance. When the exchange echoes GroupID (e.g. MAX),
// foreign groups are rejected. GroupID==0 on the order means unknown (common on
// Binance QueryOpenOrders) — still accept pin LIMIT types.
func (s *Strategy) isStrategyGridPinOpenOrder(o types.Order) bool {
	if !isGridPinOpenOrder(o) {
		return false
	}
	if s.OrderGroupID != 0 && o.GroupID != 0 && o.GroupID != s.OrderGroupID {
		return false
	}
	return true
}

func (s *Strategy) filterStrategyGridPinOpenOrders(orders []types.Order) []types.Order {
	out := make([]types.Order, 0, len(orders))
	for _, o := range orders {
		if s.isStrategyGridPinOpenOrder(o) {
			out = append(out, o)
		}
	}
	return out
}

// collectOccupiedPinPrices returns pin prices that already have a live LIMIT pin.
// A grid pin may hold at most one order (buy or sell); stacking same-price qty
// doubles exposure (NEAR-style over-long/short).
func collectOccupiedPinPrices(orders ...[]types.Order) map[string]struct{} {
	out := make(map[string]struct{})
	for _, list := range orders {
		for _, o := range list {
			if !isGridPinOpenOrder(o) {
				continue
			}
			if o.Price.IsZero() {
				continue
			}
			out[o.Price.String()] = struct{}{}
		}
	}
	return out
}

func filterSubmitOrdersByOccupiedPins(
	orders []types.SubmitOrder, occupied map[string]struct{},
) (kept []types.SubmitOrder, skipped int) {
	if len(orders) == 0 || len(occupied) == 0 {
		return orders, 0
	}
	kept = make([]types.SubmitOrder, 0, len(orders))
	for _, o := range orders {
		if _, ok := occupied[o.Price.String()]; ok {
			skipped++
			continue
		}
		kept = append(kept, o)
	}
	return kept, skipped
}

// occupiedPinPriceSet merges the local active maker book with exchange open orders.
func (s *Strategy) occupiedPinPriceSet(ctx context.Context) (map[string]struct{}, error) {
	var active []types.Order
	if s.orderExecutor != nil {
		active = s.orderExecutor.ActiveMakerOrders().Orders()
	}

	var open []types.Order
	if s.session != nil && s.session.Exchange != nil {
		oo, err := s.session.Exchange.QueryOpenOrders(ctx, s.Symbol)
		if err != nil {
			// Still return active-book occupancy so reverse/repair can avoid local stacks.
			return collectOccupiedPinPrices(active), err
		}
		open = s.filterStrategyGridPinOpenOrders(oo)
	}
	return collectOccupiedPinPrices(active, open), nil
}

func (s *Strategy) activeBookHasPinPrice(price fixedpoint.Value) bool {
	if s.orderExecutor == nil || price.IsZero() {
		return false
	}
	existing := s.orderExecutor.ActiveMakerOrders().Lookup(func(o types.Order) bool {
		return isGridPinOpenOrder(o) && o.Price.Compare(price) == 0
	})
	return existing != nil
}

// exchangeHasPinPrice reports whether the exchange already has a grid pin at price.
// Must not be called while holding writeMutex (network I/O).
func (s *Strategy) exchangeHasPinPrice(ctx context.Context, price fixedpoint.Value) bool {
	if s.session == nil || s.session.Exchange == nil || price.IsZero() {
		return false
	}
	oo, err := s.session.Exchange.QueryOpenOrders(ctx, s.Symbol)
	if err != nil {
		s.logger.WithError(err).Warnf("exchangeHasPinPrice: query open orders failed for %s", price.String())
		return false
	}
	for _, o := range s.filterStrategyGridPinOpenOrders(oo) {
		if o.Price.Compare(price) == 0 {
			return true
		}
	}
	return false
}

func pinSideKey(side types.SideType, price fixedpoint.Value) string {
	return string(side) + "|" + price.String()
}

func (s *Strategy) pinRearmTTL() time.Duration {
	if s.pinSideRearmTTL > 0 {
		return s.pinSideRearmTTL
	}
	return 3 * time.Minute
}

func (s *Strategy) notePinSideFilled(side types.SideType, price fixedpoint.Value, when time.Time) {
	if price.IsZero() || when.IsZero() {
		return
	}
	s.pinSideMu.Lock()
	defer s.pinSideMu.Unlock()
	if s.pinSideLastFill == nil {
		s.pinSideLastFill = make(map[string]time.Time)
	}
	s.pinSideLastFill[pinSideKey(side, price)] = when
}

func (s *Strategy) clearPinSideFilled(side types.SideType, price fixedpoint.Value) {
	s.pinSideMu.Lock()
	defer s.pinSideMu.Unlock()
	if s.pinSideLastFill == nil {
		return
	}
	delete(s.pinSideLastFill, pinSideKey(side, price))
}

// isPinSideCooling reports whether side@price was filled recently (repair/openGrid guard).
func (s *Strategy) isPinSideCooling(side types.SideType, price fixedpoint.Value) bool {
	s.pinSideMu.Lock()
	defer s.pinSideMu.Unlock()
	if s.pinSideLastFill == nil {
		return false
	}
	t, ok := s.pinSideLastFill[pinSideKey(side, price)]
	if !ok {
		return false
	}
	return time.Since(t) < s.pinRearmTTL()
}

// shouldSkipReverseAfterPinConsumed skips reverse when the destination pin already
// completed a same-side fill after this source order was created (duplicate sibling
// fill trying to REARM an already-consumed pin).
func (s *Strategy) shouldSkipReverseAfterPinConsumed(fill types.Order, newSide types.SideType, newPrice fixedpoint.Value) bool {
	s.pinSideMu.Lock()
	defer s.pinSideMu.Unlock()
	if s.pinSideLastFill == nil {
		return false
	}
	t, ok := s.pinSideLastFill[pinSideKey(newSide, newPrice)]
	if !ok {
		return false
	}
	created := fill.CreationTime.Time()
	if created.IsZero() {
		return false
	}
	// Destination pin filled at/after this order existed ⇒ cycle already done.
	return !t.Before(created)
}

func (s *Strategy) Initialize() error {
	s.filledOrderIDMap = types.NewSyncOrderMap()
	s.logger = log.WithFields(s.LogFields)
	s.mergedPrometheusLabels = s.newPrometheusLabels()
	s.sanitizeLifecycleOptions()
	return nil
}

// sanitizeLifecycleOptions corrects dangerous keep/recover/clear combinations that
// historically caused duplicate pin orders after restart (keep leftovers + re-openGrid).
func (s *Strategy) sanitizeLifecycleOptions() {
	if s.logger == nil {
		s.logger = log.WithFields(s.LogFields)
	}

	if s.KeepOrdersWhenShutdown && !s.RecoverOrdersWhenStart {
		s.logger.Warnf(
			"%s: keepOrdersWhenShutdown=true with recoverOrdersWhenStart=false would re-open the grid on restart and duplicate exchange orders; forcing recoverOrdersWhenStart=true",
			s.Symbol,
		)
		s.RecoverOrdersWhenStart = true
		if !s.ClearDuplicatedPriceOpenOrders {
			s.logger.Warnf(
				"%s: enabling clearDuplicatedPriceOpenOrders to cancel leftover duplicate prices on start",
				s.Symbol,
			)
			s.ClearDuplicatedPriceOpenOrders = true
		}
	}

	if s.KeepOrdersWhenShutdown && s.ClearOpenOrdersWhenStart {
		s.logger.Warnf(
			"%s: keepOrdersWhenShutdown=true with clearOpenOrdersWhenStart=true is contradictory (orders kept on stop would be cleared on start); disabling clearOpenOrdersWhenStart",
			s.Symbol,
		)
		s.ClearOpenOrdersWhenStart = false
	}
}

func (s *Strategy) getPrometheusLabels() prometheus.Labels {
	if s.mergedPrometheusLabels == nil {
		s.mergedPrometheusLabels = s.newPrometheusLabels()
	}

	return s.mergedPrometheusLabels
}

func (s *Strategy) Subscribe(session *bbgo.ExchangeSession) {
	if !s.isEnabled() {
		return
	}

	if !s.TriggerPrice.IsZero() || !s.StopLossPrice.IsZero() || !s.TakeProfitPrice.IsZero() || !s.TakeProfitRatio.IsZero() {
		session.Subscribe(types.KLineChannel, s.Symbol, types.SubscribeOptions{Interval: types.Interval1m})
	}

	if s.AutoRange != nil {
		interval := s.AutoRange.Interval()
		session.Subscribe(types.KLineChannel, s.Symbol, types.SubscribeOptions{Interval: interval})
	}

	if s.AutoBollinger != nil {
		s.AutoBollinger.defaults()
		session.Subscribe(types.KLineChannel, s.Symbol, types.SubscribeOptions{Interval: s.AutoBollinger.Interval})
	}

	if s.QuantumAllocator != nil && s.QuantumAllocator.DynamicGridRange {
		s.QuantumAllocator.defaults()
		session.Subscribe(types.KLineChannel, s.Symbol, types.SubscribeOptions{Interval: s.QuantumAllocator.BBInterval})
	}
}

// InstanceID returns the instance identifier from the current grid configuration parameters
func (s *Strategy) InstanceID() string {
	id := fmt.Sprintf("%s-%s-size-%d", ID, s.Symbol, s.GridNum)

	switch {
	case s.QuantumAllocator != nil && s.hasQuantumRange():
		id += "-" + s.QuantumAllocator.String()
	case s.AutoBollinger != nil:
		id += "-autoBoll-" + s.AutoBollinger.String()
	case s.AutoRange != nil:
		id += "-autoRange-" + s.AutoRange.String()
	default:
		id += "-" + s.UpperPrice.String() + "-" + s.LowerPrice.String()
	}

	return id
}

func (s *Strategy) checkSpread() error {
	gridNum := fixedpoint.NewFromInt(s.GridNum)
	spread := s.ProfitSpread
	if spread.IsZero() {
		spread = s.UpperPrice.Sub(s.LowerPrice).Div(gridNum)
	}

	feeRate := s.FeeRate
	if feeRate.IsZero() {
		feeRate = fixedpoint.NewFromFloat(0.075 * 0.01)
	}

	// the min fee rate from 2 maker/taker orders (with 0.1 rate for profit)
	gridFeeRate := feeRate.Mul(fixedpoint.NewFromFloat(2.01))

	if spread.Div(s.LowerPrice).Compare(gridFeeRate) < 0 {
		return fmt.Errorf("profitSpread %f %s is too small for lower price, less than the grid fee rate: %s", spread.Float64(), spread.Div(s.LowerPrice).Percentage(), gridFeeRate.Percentage())
	}

	if spread.Div(s.UpperPrice).Compare(gridFeeRate) < 0 {
		return fmt.Errorf("profitSpread %f %s is too small for upper price, less than the grid fee rate: %s", spread.Float64(), spread.Div(s.UpperPrice).Percentage(), gridFeeRate.Percentage())
	}

	return nil
}

func (s *Strategy) calculateProfit(o types.Order, buyPrice, buyQuantity fixedpoint.Value) *GridProfit {
	if s.isCoinM() {
		qty := o.Quantity
		if buyQuantity.Sign() > 0 {
			qty = fixedpoint.Min(qty, buyQuantity)
		}
		return s.calculateCoinMRoundTripProfit(buyPrice, o.Price, qty, o)
	}

	if s.EarnBase {
		// sell quantity - buy quantity
		profitQuantity := o.Quantity.Sub(buyQuantity)
		profit := &GridProfit{
			Currency: s.Market.BaseCurrency,
			Profit:   profitQuantity,
			Time:     o.UpdateTime.Time(),
			Order:    o,
		}
		return profit
	}

	// earn quote
	// (sell_price - buy_price) * quantity
	profitQuantity := o.Price.Sub(buyPrice).Mul(o.Quantity)
	profit := &GridProfit{
		Currency: s.Market.QuoteCurrency,
		Profit:   profitQuantity,
		Time:     o.UpdateTime.Time(),
		Order:    o,
	}
	return profit
}

// calculateCoinMRoundTripProfit computes realized inverse PnL in base:
//
//	contractValue * qty * (1/buyPrice - 1/sellPrice)
func (s *Strategy) calculateCoinMRoundTripProfit(
	buyPrice, sellPrice, qty fixedpoint.Value, o types.Order,
) *GridProfit {
	if buyPrice.IsZero() || sellPrice.IsZero() || qty.IsZero() || s.Market.ContractValue.IsZero() {
		return nil
	}
	profitQuantity := s.Market.ContractValue.Mul(qty).Mul(
		fixedpoint.One.Div(buyPrice).Sub(fixedpoint.One.Div(sellPrice)),
	)
	return &GridProfit{
		Currency: s.Market.BaseCurrency,
		Profit:   profitQuantity,
		Time:     o.UpdateTime.Time(),
		Order:    o,
	}
}

// positionBeforeFill reconstructs position base before this fill was applied
// (trade collector updates Position before ActiveOrderBook OnFilled).
func (s *Strategy) positionBeforeFill(o types.Order, executedQuantity fixedpoint.Value) (fixedpoint.Value, bool) {
	if s.Position == nil {
		return fixedpoint.Zero, false
	}
	base := s.Position.GetBase()
	switch o.Side {
	case types.SideTypeSell:
		return base.Add(executedQuantity), true
	case types.SideTypeBuy:
		return base.Sub(executedQuantity), true
	default:
		return fixedpoint.Zero, false
	}
}

// coinMPositionBeforeFill is kept as an alias for existing tests/callers.
func (s *Strategy) coinMPositionBeforeFill(o types.Order, executedQuantity fixedpoint.Value) (fixedpoint.Value, bool) {
	return s.positionBeforeFill(o, executedQuantity)
}

// syncPositionFromExchange seeds strategy Position from exchange positionRisk.
// Critical when resetPositionWhenStart clears local state while the account still
// holds a short/long — otherwise closing fills look like openings and Slack skips
// the real Binance realizedPnl.
func (s *Strategy) syncPositionFromExchange(ctx context.Context) error {
	if s.session == nil || s.Position == nil || !s.session.Futures {
		return nil
	}
	riskSvc, ok := s.session.Exchange.(types.ExchangeRiskService)
	if !ok {
		return nil
	}
	risks, err := riskSvc.QueryPositionRisk(ctx, s.Symbol)
	if err != nil {
		return err
	}
	for _, risk := range risks {
		if risk.Symbol != s.Symbol {
			continue
		}
		amt := risk.PositionAmount
		if amt.IsZero() {
			s.logger.Infof("exchange position %s is flat — local Position left at base=%s", s.Symbol, s.Position.GetBase().String())
			return nil
		}
		_ = s.Position.ModifyBase(amt)
		if !risk.EntryPrice.IsZero() {
			_ = s.Position.ModifyAverageCost(risk.EntryPrice)
		}
		s.logger.Infof("synced Position from exchange: %s base=%s avgCost=%s (entry=%s mark=%s upnl=%s)",
			s.Symbol, amt.String(), s.Position.GetAverageCost().String(),
			risk.EntryPrice.String(), risk.MarkPrice.String(), risk.UnrealizedPnL.String())
		return nil
	}
	return nil
}

// usdtmShouldRealizeRound reports whether this fill should emit Slack grid profit.
// Prefer Position-based closing; also emit when exchange realizedPnl for this order
// is non-zero (covers resetPosition / drifted Position misses).
func (s *Strategy) usdtmShouldRealizeRound(o types.Order, executedQuantity fixedpoint.Value) (closing bool, closeQty fixedpoint.Value) {
	before, ok := s.positionBeforeFill(o, executedQuantity)
	if ok {
		switch o.Side {
		case types.SideTypeSell:
			if before.Sign() > 0 {
				return true, fixedpoint.Min(executedQuantity, before)
			}
		case types.SideTypeBuy:
			if before.Sign() < 0 {
				return true, fixedpoint.Min(executedQuantity, before.Abs())
			}
		}
	}
	if ex, has := s.peekOrderExchangeRealized(o.OrderID); has && !ex.IsZero() {
		s.logger.Warnf("USDT-M grid: Position did not mark order #%d as closing, but exchange realizedPnl=%s — emitting Slack profit",
			o.OrderID, ex.String())
		return true, executedQuantity
	}
	return false, fixedpoint.Zero
}

func (s *Strategy) verifyOrderTrades(o types.Order, trades []types.Trade) bool {
	tq := tradingutil.AggregateTradesQuantity(trades)

	// on MAX: if order.status == filled, it does not mean order.executedQuantity == order.quantity
	// order.executedQuantity can be less than order.quantity
	// so here we use executed quantity to check if the total trade quantity matches to order.executedQuantity
	executedQuantity := o.ExecutedQuantity
	if executedQuantity.IsZero() {
		// fall back to the original quantity if the executed quantity is zero
		executedQuantity = o.Quantity
	}

	// early return here if it matches
	c := tq.Compare(executedQuantity)
	if c == 0 {
		return true
	}

	if c < 0 {
		s.logger.Warnf("order trades missing. expected: %s got: %s",
			executedQuantity.String(),
			tq.String())
		return false
	} else if c > 0 {
		s.logger.Errorf("aggregated trade quantity %s > order executed quantity %s, something is wrong, please check", tq.String(), executedQuantity.String())
		return true
	}

	// shouldn't reach here
	return true
}

// aggregateOrderQuoteAmountAndFee collects the base fee quantity from the given order
// it falls back to query the trades via the RESTful API when the websocket trades are not all received.
func (s *Strategy) aggregateOrderQuoteAmountAndFee(o types.Order) (fixedpoint.Value, fixedpoint.Value, string) {
	// try to get the received trades (websocket trades)
	orderTrades := s.historicalTrades.GetOrderTrades(o)
	if len(orderTrades) > 0 {
		s.logger.Infof("GRID: found filled order trades: %+v", orderTrades)
	}

	// Spot/USDT-M: buy fee in base, sell fee in quote.
	// Coin-M: fee is usually charged in base on both sides.
	feeCurrency := s.Market.BaseCurrency
	if !s.isCoinM() && o.Side == types.SideTypeSell {
		feeCurrency = s.Market.QuoteCurrency
	}

	for maxTries := maxNumberOfOrderTradesQueryTries; maxTries > 0; maxTries-- {
		// if one of the trades is missing, we need to query the trades from the RESTful API
		if s.verifyOrderTrades(o, orderTrades) {
			// if trades are verified
			quoteAmount := tradingutil.AggregateTradesQuoteQuantity(orderTrades)
			fees := tradingutil.CollectTradeFee(orderTrades)
			if fee, ok := fees[feeCurrency]; ok {
				return quoteAmount, fee, feeCurrency
			}
			for ccy, fee := range fees {
				if fee.Sign() > 0 {
					return quoteAmount, fee, ccy
				}
			}
			return quoteAmount, fixedpoint.Zero, feeCurrency
		}

		// if we don't support orderQueryService, then we should just skip
		if s.orderQueryService == nil {
			return fixedpoint.Zero, fixedpoint.Zero, feeCurrency
		}

		s.logger.Warnf("GRID: missing #%d order trades or missing trade fee, pulling order trades from API", o.OrderID)

		// if orderQueryService is supported, use it to query the trades of the filled order
		apiOrderTrades, err := retry.QueryOrderTradesUntilSuccessful(context.Background(), s.orderQueryService, types.OrderQuery{
			Symbol:  o.Symbol,
			OrderID: strconv.FormatUint(o.OrderID, 10),
		})
		if err != nil {
			s.logger.WithError(err).Errorf("query #%d order trades error", o.OrderID)
		} else {
			s.logger.Infof("GRID: fetched api #%d order trades: %+v", o.OrderID, apiOrderTrades)
			orderTrades = apiOrderTrades
		}
	}

	quoteAmount := tradingutil.AggregateTradesQuoteQuantity(orderTrades)
	// still try to aggregate the trades quantity if we can:
	fees := tradingutil.CollectTradeFee(orderTrades)
	if fee, ok := fees[feeCurrency]; ok {
		return quoteAmount, fee, feeCurrency
	}
	// Futures maker fee is often paid in BNB (or another platform token), not quote/base.
	for ccy, fee := range fees {
		if fee.Sign() > 0 {
			return quoteAmount, fee, ccy
		}
	}

	return quoteAmount, fixedpoint.Zero, feeCurrency
}

func (s *Strategy) addOrderExchangeRealized(orderID uint64, pnl fixedpoint.Value) {
	s.profitMu.Lock()
	defer s.profitMu.Unlock()
	if s.orderExchangeRealized == nil {
		s.orderExchangeRealized = make(map[uint64]fixedpoint.Value)
	}
	s.orderExchangeRealized[orderID] = s.orderExchangeRealized[orderID].Add(pnl)
}

func (s *Strategy) peekOrderExchangeRealized(orderID uint64) (fixedpoint.Value, bool) {
	s.profitMu.Lock()
	defer s.profitMu.Unlock()
	if s.orderExchangeRealized == nil {
		return fixedpoint.Zero, false
	}
	v, ok := s.orderExchangeRealized[orderID]
	return v, ok
}

func (s *Strategy) takeOrderExchangeRealized(orderID uint64) (fixedpoint.Value, bool) {
	s.profitMu.Lock()
	defer s.profitMu.Unlock()
	if s.orderExchangeRealized == nil {
		return fixedpoint.Zero, false
	}
	v, ok := s.orderExchangeRealized[orderID]
	if ok {
		delete(s.orderExchangeRealized, orderID)
	}
	return v, ok
}

func (s *Strategy) addOrderPositionProfit(orderID uint64, profit fixedpoint.Value) {
	s.profitMu.Lock()
	defer s.profitMu.Unlock()
	if s.orderPositionProfit == nil {
		s.orderPositionProfit = make(map[uint64]fixedpoint.Value)
	}
	s.orderPositionProfit[orderID] = s.orderPositionProfit[orderID].Add(profit)
}

func (s *Strategy) peekOrderPositionProfit(orderID uint64) (fixedpoint.Value, bool) {
	s.profitMu.Lock()
	defer s.profitMu.Unlock()
	if s.orderPositionProfit == nil {
		return fixedpoint.Zero, false
	}
	v, ok := s.orderPositionProfit[orderID]
	return v, ok
}

func (s *Strategy) takeOrderPositionProfit(orderID uint64) (fixedpoint.Value, bool) {
	s.profitMu.Lock()
	defer s.profitMu.Unlock()
	if s.orderPositionProfit == nil {
		return fixedpoint.Zero, false
	}
	v, ok := s.orderPositionProfit[orderID]
	if ok {
		delete(s.orderPositionProfit, orderID)
	}
	return v, ok
}

func (s *Strategy) discardOrderProfitAccumulators(orderID uint64) {
	_, _ = s.takeOrderExchangeRealized(orderID)
	_, _ = s.takeOrderPositionProfit(orderID)
}

// gridProfitFromPositionAvgCost builds GridProfit preferring exchange realizedPnl
// (trade.PnL), then Position avg-cost PnL, and always attaches twin-pin theoretical
// profit for tuning when twinPinFallback is provided.
// Accumulators are peeked only — call consumeOrderProfitAccumulators after the
// reverse order is placed successfully so a submit failure can retry the same PnL.
func (s *Strategy) gridProfitFromPositionAvgCost(o types.Order, twinPinFallback func() *GridProfit) *GridProfit {
	var twinPin fixedpoint.Value
	if twinPinFallback != nil {
		if twin := twinPinFallback(); twin != nil {
			twinPin = twin.Profit
		}
	}

	var realized fixedpoint.Value
	var ok bool
	if realized, ok = s.peekOrderExchangeRealized(o.OrderID); ok {
		// prefer exchange; Position PnL ignored for the value (still discarded on consume)
	} else if realized, ok = s.peekOrderPositionProfit(o.OrderID); ok {
		s.logger.Warnf("USDT-M grid: using Position avg-cost PnL for order #%d (exchange realizedPnl missing)", o.OrderID)
	}

	if ok {
		return &GridProfit{
			Symbol:         s.Symbol,
			Currency:       s.Market.QuoteCurrency,
			Profit:         realized,
			RealizedProfit: realized,
			TwinPinProfit:  twinPin,
			TwinPinSet:     true,
			Time:           o.UpdateTime.Time(),
			Order:          o,
		}
	}
	if twinPinFallback != nil {
		s.logger.Warnf("USDT-M grid: missing realized PnL for order #%d, falling back to twin-pin profit", o.OrderID)
		p := twinPinFallback()
		if p != nil {
			p.Symbol = s.Symbol
			p.TwinPinProfit = p.Profit
			p.TwinPinSet = true
			p.RealizedProfit = p.Profit
		}
		return p
	}
	return nil
}

func (s *Strategy) consumeOrderProfitAccumulators(orderID uint64) {
	s.discardOrderProfitAccumulators(orderID)
}

func (s *Strategy) processFilledOrder(o types.Order) {
	var profit *GridProfit = nil

	// check order fee
	newSide := types.SideTypeSell
	newPrice := o.Price

	executedQuantity := o.ExecutedQuantity
	// A safeguard check, fallback to the original quantity
	if executedQuantity.IsZero() {
		executedQuantity = o.Quantity
	}

	newQuantity := executedQuantity

	if o.ExecutedQuantity.Compare(o.Quantity) != 0 {
		s.logger.Warnf("order #%d is filled, but order executed quantity %s != order quantity %s, something is wrong", o.OrderID, o.ExecutedQuantity, o.Quantity)
	}

	/*
		if o.AveragePrice.Sign() > 0 {
			executedPrice = o.AveragePrice
		}
	*/

	// collect trades for fee
	// fee calculation is used to reduce the order quantity
	// because when 1.0 BTC buy order is filled without FEE token, then we will actually get 1.0 * (1 - feeRate) BTC
	// if we don't reduce the sell quantity, than we might fail to place the sell order
	orderExecutedQuoteAmount, fee, feeCurrency := s.aggregateOrderQuoteAmountAndFee(o)
	s.logger.Infof("GRID ORDER #%d %s FEE: %s %s",
		o.OrderID, o.Side,
		fee.String(), feeCurrency)

	coinM := s.isCoinM()

	switch o.Side {
	case types.SideTypeSell:
		newSide = types.SideTypeBuy

		if !s.ProfitSpread.IsZero() {
			newPrice = newPrice.Sub(s.ProfitSpread)
		} else {
			if pin, ok := s.grid.NextLowerPin(newPrice); ok {
				newPrice = fixedpoint.Value(pin)
			}
		}

		if coinM {
			// Coin-M: quantity is contracts; fee is paid in base wallet — keep contract size fixed.
			newQuantity = executedQuantity
			if s.QuantityOrAmount.Quantity.Sign() > 0 {
				newQuantity = fixedpoint.Max(s.QuantityOrAmount.Quantity, o.Quantity)
			}
			// Only realize PnL when this sell closes/reduces a long. Opening/increasing a short
			// is not realized profit (reverse buy has not filled yet).
			if before, ok := s.positionBeforeFill(o, executedQuantity); ok && before.Sign() > 0 {
				profit = s.calculateCoinMRoundTripProfit(newPrice, o.Price, newQuantity, o)
			}
		} else if s.Compound || s.EarnBase {
			// use the profit to buy more inventory in the grid
			// if it's not using the platform fee currency, reduce the quote quantity for the buy order
			if feeCurrency == s.Market.QuoteCurrency && fee.Sign() > 0 {
				orderExecutedQuoteAmount = orderExecutedQuoteAmount.Sub(fee)
			}

			// for quote amount, always round down with price precision to prevent the quote currency fund locking rounding issue
			origQuoteAmount := orderExecutedQuoteAmount
			orderExecutedQuoteAmount = orderExecutedQuoteAmount.Round(s.Market.PricePrecision, fixedpoint.Down)
			s.logger.Infof("round down %s %s order quote quantity %s to %s by quote precision %d", s.Symbol, newSide, origQuoteAmount.String(), orderExecutedQuoteAmount.String(), s.Market.PricePrecision)

			newQuantity = orderExecutedQuoteAmount.Div(newPrice)

			origQuantity := newQuantity
			newQuantity = newQuantity.Round(s.Market.VolumePrecision, fixedpoint.Down)

			// the newQuantity should not be less than the original order quantity
			newQuantity = fixedpoint.Max(newQuantity, o.Quantity)
			s.logger.Infof("round down %s %s order base quantity %s to %s by base precision %d", s.Symbol, newSide, origQuantity.String(), newQuantity.String(), s.Market.VolumePrecision)

		} else if s.QuantityOrAmount.Quantity.Sign() > 0 {
			newQuantity = s.QuantityOrAmount.Quantity

			newQuantity = fixedpoint.Max(newQuantity, o.Quantity)
		}

		if !coinM {
			// Spot: a filled sell implies prior inventory — keep legacy twin-pin profit.
			// USDT-M: realize when this sell closes/reduces a long, or exchange rp≠0.
			if !s.isUSDTMFutures() {
				profit = s.calculateProfit(o, newPrice, newQuantity)
			} else if closing, closeQty := s.usdtmShouldRealizeRound(o, executedQuantity); closing {
				profit = s.gridProfitFromPositionAvgCost(o, func() *GridProfit {
					return s.calculateProfit(o, newPrice, closeQty)
				})
			}
		}

	case types.SideTypeBuy:
		newSide = types.SideTypeSell
		if !s.ProfitSpread.IsZero() {
			newPrice = newPrice.Add(s.ProfitSpread)
		} else {
			if pin, ok := s.grid.NextHigherPin(newPrice); ok {
				newPrice = fixedpoint.Value(pin)
			}
		}

		if coinM {
			newQuantity = executedQuantity
			if s.QuantityOrAmount.Quantity.Sign() > 0 {
				newQuantity = s.QuantityOrAmount.Quantity
			}
			newQuantity = newQuantity.Round(s.Market.VolumePrecision, fixedpoint.Down)
			// Realize PnL only when this buy closes/reduces a short (round-trip complete).
			if before, ok := s.positionBeforeFill(o, executedQuantity); ok && before.Sign() < 0 {
				// Twin sell pin (newPrice) approximates the short entry / closing sell price.
				profit = s.calculateCoinMRoundTripProfit(o.Price, newPrice, newQuantity, o)
			}
		} else {
			if feeCurrency == s.Market.BaseCurrency && fee.Sign() > 0 {
				newQuantity = newQuantity.Sub(fee)
			}

			// if EarnBase is enabled, we should sell less to get the same quote amount back
			if s.EarnBase {
				newQuantity = orderExecutedQuoteAmount.Div(newPrice).Sub(fee)
			}

			// always round down the base quantity for placing sell order to avoid the base currency fund locking issue
			origQuantity := newQuantity
			newQuantity = newQuantity.Round(s.Market.VolumePrecision, fixedpoint.Down)
			s.logger.Infof("round down sell order quantity %s to %s by base quantity precision %d", origQuantity.String(), newQuantity.String(), s.Market.VolumePrecision)

			// USDT-M: realize when buy closes/reduces a short, or exchange rp≠0.
			if s.isUSDTMFutures() {
				if closing, closeQty := s.usdtmShouldRealizeRound(o, executedQuantity); closing {
					profit = s.gridProfitFromPositionAvgCost(o, func() *GridProfit {
						return s.calculateProfit(types.Order{
							SubmitOrder: types.SubmitOrder{
								Price:    newPrice,
								Quantity: closeQty,
								Side:     types.SideTypeSell,
							},
							UpdateTime: o.UpdateTime,
						}, o.Price, closeQty)
					})
				}
			}
		}
	}

	if newQuantity.Compare(s.Market.MinQuantity) < 0 {
		s.logger.Infof("new quantity %s @ price %s is less than min base quantity %s, please check it. it may due to trading fee or the min base quantity setting changes", newQuantity.String(), newPrice.String(), s.Market.MinQuantity.String())
	}

	if !s.shouldPlaceGridOrderWithEntry(newSide, newPrice, o.Price) {
		base, avg := s.Position.GetBaseAndAverageCost()
		gate := "avgCost"
		if s.isCleanGridInventory() {
			gate = "pin"
		}
		s.logger.Infof(
			"skip GRID REVERSE ORDER %s @ %s: would close at a loss after fee (gate=%s fill=%s base=%s avgCost=%s gross=%s fee=%s net=%s feeRate=%s); flat must be profitable",
			newSide, newPrice.String(), gate, o.Price.String(), base.String(), avg.String(),
			s.Position.UnrealizedProfit(newPrice).String(),
			s.estimatedCloseFee(newPrice).String(),
			s.netCloseProfitAt(newPrice).String(),
			s.closingFeeRate().Percentage(),
		)
		if profit != nil {
			s.consumeOrderProfitAccumulators(o.OrderID)
		} else {
			s.discardOrderProfitAccumulators(o.OrderID)
		}
		return
	}

	orderForm := s.newGridLimitOrder(newSide, newPrice, newQuantity)
	orderForm = s.applyUSDTMReverseOrderFlags(orderForm)

	s.logger.Infof("SUBMIT GRID REVERSE ORDER: %s reduceOnly=%v", orderForm.String(), orderForm.ReduceOnly)

	writeCtx := s.getWriteContext()
	// Query exchange before taking writeMutex (avoid deadlock with order callbacks).
	exchangeOccupied := s.exchangeHasPinPrice(writeCtx, newPrice)

	s.lockWriteOrders()
	defer s.unlockWriteOrders()

	// One pin → one order. Also reject REARM when destination pin already completed
	// a same-side fill after this source order was created (duplicate sibling fill).
	if exchangeOccupied || s.activeBookHasPinPrice(newPrice) ||
		s.shouldSkipReverseAfterPinConsumed(o, newSide, newPrice) {
		s.logger.Warnf(
			"skip GRID REVERSE ORDER %s @ %s qty=%s: pin occupied or already consumed (avoid stacked exposure from filled #%d)",
			newSide, newPrice.String(), newQuantity.String(), o.OrderID,
		)
		if profit != nil {
			s.consumeOrderProfitAccumulators(o.OrderID)
		} else {
			s.discardOrderProfitAccumulators(o.OrderID)
		}
		// Still record the filled pin so repair/openGrid cools down.
		s.notePinSideFilled(o.Side, o.Price, o.UpdateTime.Time())
		return
	}

	// Twin progress: block re-placing the pin we filled; rearm reverse destination.
	s.notePinSideFilled(o.Side, o.Price, o.UpdateTime.Time())
	s.clearPinSideFilled(newSide, newPrice)

	createdOrders, err := s.orderExecutor.SubmitOrders(writeCtx, orderForm)
	if err != nil {
		s.logger.WithError(err).Errorf("GRID REVERSE ORDER SUBMISSION ERROR: order: %s", orderForm.String())
		return
	}
	if len(createdOrders) == 0 {
		s.logger.Errorf("GRID REVERSE ORDER SUBMISSION returned empty orders: %s (often -2019 margin; recover will try reduceOnly repair)", orderForm.String())
		return
	}

	s.logger.Infof("GRID REVERSE ORDER IS CREATED: %+v", createdOrders)

	// we calculate profit only when the order is placed successfully
	if profit != nil {
		if s.recovering.Load() {
			s.logger.Infof("skip grid profit during recover (already counted live): %+v", profit)
			s.consumeOrderProfitAccumulators(o.OrderID)
			return
		}
		s.consumeOrderProfitAccumulators(o.OrderID)
		s.GridProfitStats.AddProfit(profit)
		total := s.GridProfitStats.TotalQuoteProfit
		if profit.Currency == s.Market.BaseCurrency {
			total = s.GridProfitStats.TotalBaseProfit
		}
		s.logger.Infof("GENERATED GRID PROFIT: realized=%s twinPin=%s cumulative=%s twinPinCum=%s rounds=%d order=#%d; TOTAL=%f %s",
			profit.Profit.String(), profit.TwinPinProfit.String(),
			profit.CumulativeRealized.String(), profit.CumulativeTwinPin.String(),
			profit.ArbitrageCount, profit.Order.OrderID,
			total.Float64(), profit.Currency)
		s.EmitGridProfit(s.GridProfitStats, profit)
	} else {
		// Opening / non-closing fills: drop any rp=0 accumulators for this order.
		s.discardOrderProfitAccumulators(o.OrderID)
	}
}

// handleOrderFilled is called when an order status is FILLED
func (s *Strategy) handleOrderFilled(o types.Order) {
	if s.grid == nil {
		s.logger.Warn("grid is not opened yet, skip order update event")
		return
	}

	if s.filledOrderIDMap.Exists(o.OrderID) {
		s.logger.Warnf("duplicated id (%d) of filled order detected", o.OrderID)
		return
	}
	s.filledOrderIDMap.Add(o)

	s.logger.Infof("GRID ORDER FILLED: %s", o.String())
	s.updateFilledOrderMetrics(o)
	s.processFilledOrder(o)
}

func (s *Strategy) checkRequiredInvestmentByQuantity(
	baseBalance, quoteBalance, quantity, lastPrice fixedpoint.Value, pins []grid2types.Pin,
) (requiredBase, requiredQuote fixedpoint.Value, err error) {
	// check more investment budget details
	requiredBase = fixedpoint.Zero
	requiredQuote = fixedpoint.Zero

	// when we need to place a buy-to-sell conversion order, we need to mark the price
	si := -1
	for i, pin := range slices.Backward(pins) {

		price := fixedpoint.Value(pin)

		// TODO: add fee if we don't have the platform token. BNB, OKB or MAX...
		if price.Compare(lastPrice) >= 0 {
			si = i
			// for orders that sell
			// if we still have the base balance
			if requiredBase.Add(quantity).Compare(baseBalance) <= 0 {
				requiredBase = requiredBase.Add(quantity)
			} else if i > 0 { // we do not want to sell at i == 0
				if s.isUSDTMFutures() && !s.LongOnly {
					// USDT-M: open short with quote margin; do not convert to buy
					requiredQuote = requiredQuote.Add(quantity.Mul(price))
				} else {
					// Spot / LongOnly: convert sell to buy quote at the next lower pin
					nextLowerPin := pins[i-1]
					nextLowerPrice := fixedpoint.Value(nextLowerPin)
					requiredQuote = requiredQuote.Add(quantity.Mul(nextLowerPrice))
				}
			}
		} else {
			// for orders that buy
			if i+1 == si {
				continue
			}
			// ShortOnly: buys only cover shorts — skip buy budget when flat/long.
			if s.ShortOnly && (s.Position == nil || s.Position.GetBase().Sign() >= 0) {
				continue
			}
			requiredQuote = requiredQuote.Add(quantity.Mul(price))
		}
	}

	// apply leverage once on the accumulated quote notional.
	// NOTE: previously the division was done inside the loop, which divided the
	// running accumulator by leverage on every order and under-reported the
	// required margin (e.g. 3 buy orders with leverage 3 => divided 3 times).
	if s.Leverage.Sign() > 0 {
		leverage := s.Leverage
		if leverage.Compare(fixedpoint.NewFromFloat(10)) > 0 {
			leverage = fixedpoint.NewFromFloat(10)
		}
		requiredQuote = requiredQuote.Div(leverage)
	}

	if requiredBase.Compare(baseBalance) > 0 && requiredQuote.Compare(quoteBalance) > 0 {
		return requiredBase, requiredQuote, fmt.Errorf("both base balance (%f %s) or quote balance (%f %s) is not enough, required = base %f + quote %f",
			baseBalance.Float64(), s.Market.BaseCurrency,
			quoteBalance.Float64(), s.Market.QuoteCurrency,
			requiredBase.Float64(),
			requiredQuote.Float64())
	}

	if requiredBase.Compare(baseBalance) > 0 {
		return requiredBase, requiredQuote, fmt.Errorf("base balance (%f %s), required = base %f",
			baseBalance.Float64(), s.Market.BaseCurrency,
			requiredBase.Float64(),
		)
	}

	if requiredQuote.Compare(quoteBalance) > 0 {
		return requiredBase, requiredQuote, fmt.Errorf("quote balance (%f %s) is not enough, required = quote %f",
			quoteBalance.Float64(), s.Market.QuoteCurrency,
			requiredQuote.Float64(),
		)
	}

	return requiredBase, requiredQuote, nil
}

func (s *Strategy) checkRequiredInvestmentByAmount(
	baseBalance, quoteBalance, amount, lastPrice fixedpoint.Value, pins []grid2types.Pin,
) (requiredBase, requiredQuote fixedpoint.Value, err error) {

	// check more investment budget details
	requiredBase = fixedpoint.Zero
	requiredQuote = fixedpoint.Zero

	// when we need to place a buy-to-sell conversion order, we need to mark the price
	si := -1
	for i, pin := range slices.Backward(pins) {

		price := fixedpoint.Value(pin)

		// TODO: add fee if we don't have the platform token. BNB, OKB or MAX...
		if price.Compare(lastPrice) >= 0 {
			si = i
			// for orders that sell
			// if we still have the base balance
			quantity := amount.Div(lastPrice)
			if requiredBase.Add(quantity).Compare(baseBalance) <= 0 {
				requiredBase = requiredBase.Add(quantity)
			} else if i > 0 { // we do not want to sell at i == 0
				if s.isUSDTMFutures() {
					requiredQuote = requiredQuote.Add(quantity.Mul(price))
				} else {
					// Spot: convert sell to buy quote at the next lower pin
					nextLowerPin := pins[i-1]
					nextLowerPrice := fixedpoint.Value(nextLowerPin)
					requiredQuote = requiredQuote.Add(quantity.Mul(nextLowerPrice))
				}
			}
		} else {
			// for orders that buy
			if s.ProfitSpread.IsZero() && i+1 == si {
				continue
			}

			requiredQuote = requiredQuote.Add(amount)
		}
	}

	// apply leverage once on the accumulated quote notional (see checkRequiredInvestmentByQuantity).
	if s.Leverage.Sign() > 0 {
		leverage := s.Leverage
		if leverage.Compare(fixedpoint.NewFromFloat(10)) > 0 {
			leverage = fixedpoint.NewFromFloat(10)
		}
		requiredQuote = requiredQuote.Div(leverage)
	}

	if requiredBase.Compare(baseBalance) > 0 && requiredQuote.Compare(quoteBalance) > 0 {
		return requiredBase, requiredQuote, fmt.Errorf("both base balance (%f %s) or quote balance (%f %s) is not enough, required = base %f + quote %f",
			baseBalance.Float64(), s.Market.BaseCurrency,
			quoteBalance.Float64(), s.Market.QuoteCurrency,
			requiredBase.Float64(),
			requiredQuote.Float64())
	}

	if requiredBase.Compare(baseBalance) > 0 {
		return requiredBase, requiredQuote, fmt.Errorf("base balance (%f %s), required = base %f",
			baseBalance.Float64(), s.Market.BaseCurrency,
			requiredBase.Float64(),
		)
	}

	if requiredQuote.Compare(quoteBalance) > 0 {
		return requiredBase, requiredQuote, fmt.Errorf("quote balance (%f %s) is not enough, required = quote %f",
			quoteBalance.Float64(), s.Market.QuoteCurrency,
			requiredQuote.Float64(),
		)
	}

	return requiredBase, requiredQuote, nil
}

func (s *Strategy) calculateQuoteInvestmentQuantity(
	quoteInvestment, lastPrice fixedpoint.Value, pins []grid2types.Pin,
) (fixedpoint.Value, error) {
	// quoteInvestment = (p1 * q) + (p2 * q) + (p3 * q) + ....
	// =>
	// quoteInvestment = (p1 + p2 + p3) * q
	// q = quoteInvestment / (p1 + p2 + p3)
	totalQuotePrice := fixedpoint.Zero
	si := len(pins)
	cntOrder := 0
	for i, pin := range slices.Backward(pins) {

		price := fixedpoint.Value(pin)

		if price.Compare(lastPrice) >= 0 {
			si = i

			// do not place sell order on the bottom price
			if i == 0 {
				continue
			}

			// for orders that sell
			// if we still have the base balance
			// quantity := amount.Div(lastPrice)
			if s.ProfitSpread.Sign() > 0 {
				totalQuotePrice = totalQuotePrice.Add(price)
			} else { // we do not want to sell at i == 0
				// convert sell to buy quote and add to requiredQuote
				nextLowerPin := pins[i-1]
				nextLowerPrice := fixedpoint.Value(nextLowerPin)
				totalQuotePrice = totalQuotePrice.Add(nextLowerPrice)
			}

			cntOrder++
		} else {
			// for orders that buy
			if s.ProfitSpread.IsZero() && i+1 == si {
				continue
			}

			// should never place a buy order at the upper price
			if i == len(pins)-1 {
				continue
			}

			totalQuotePrice = totalQuotePrice.Add(price)
			cntOrder++
		}
	}

	orderDusts := fixedpoint.NewFromFloat(math.Pow10(-s.Market.PricePrecision) * float64(cntOrder))
	adjustedQuoteInvestment := quoteInvestment.Sub(orderDusts)
	q := adjustedQuoteInvestment.Div(totalQuotePrice)
	s.logger.Infof("calculateQuoteInvestmentQuantity: adjustedQuoteInvestment=%f sumOfPrice=%f quantity=%f", adjustedQuoteInvestment.Float64(), totalQuotePrice.Float64(), q.Float64())
	return q, nil
}

func (s *Strategy) calculateBaseQuoteInvestmentQuantity(
	quoteInvestment, baseInvestment, lastPrice fixedpoint.Value, pins []grid2types.Pin,
) (fixedpoint.Value, error) {
	s.logger.Infof("calculating quantity by base/quote investment: %f / %f", baseInvestment.Float64(), quoteInvestment.Float64())
	// q_p1 = q_p2 = q_p3 = q_p4
	// baseInvestment = q_p1 + q_p2 + q_p3 + q_p4 + ....
	// baseInvestment = numberOfSellOrders * q
	// maxBaseQuantity = baseInvestment / numberOfSellOrders
	// if maxBaseQuantity < minQuantity or maxBaseQuantity * priceLowest < minNotional
	// then reduce the numberOfSellOrders
	numberOfSellOrders := s.BaseGridNum

	// if it's not configured, calculate the number of sell orders
	if numberOfSellOrders == 0 {
		for _, pin := range slices.Backward(pins) {

			price := fixedpoint.Value(pin)
			sellPrice := price
			if s.ProfitSpread.Sign() > 0 {
				sellPrice = sellPrice.Add(s.ProfitSpread)
			}

			if sellPrice.Compare(lastPrice) < 0 {
				break
			}

			numberOfSellOrders++
		}

		// avoid placing a sell order above the last price
		if numberOfSellOrders > 0 {
			numberOfSellOrders--
		}

		s.logger.Infof("calculated number of sell orders: %d", numberOfSellOrders)
	}

	// if the maxBaseQuantity is less than minQuantity, then we need to reduce the number of the sell orders
	// so that the quantity can be increased.
	baseQuantity := s.Market.TruncateQuantity(
		baseInvestment.Div(
			fixedpoint.NewFromInt(
				int64(numberOfSellOrders))))

	minBaseQuantity := fixedpoint.Max(
		s.Market.MinNotional.Div(s.UpperPrice),
		s.Market.MinQuantity)

	if baseQuantity.Compare(minBaseQuantity) <= 0 {
		s.logger.Infof("base quantity %s is less than min base quantity: %s, adjusting...", baseQuantity.String(), minBaseQuantity.String())

		baseQuantity = s.Market.RoundUpQuantityByPrecision(minBaseQuantity)
		numberOfSellOrders = int(math.Floor(baseInvestment.Div(baseQuantity).Float64()))

		s.logger.Infof("adjusted base quantity to %s", baseQuantity.String())
	}

	s.logger.Infof("grid base investment sell orders: %d", numberOfSellOrders)
	s.logger.Infof("grid base investment quantity: %f (base investment) / %d (number of sell orders) = %f (base quantity per order)", baseInvestment.Float64(), numberOfSellOrders, baseQuantity.Float64())

	// calculate quantity with quote investment
	totalQuotePrice := fixedpoint.Zero
	// quoteInvestment = (p1 * q) + (p2 * q) + (p3 * q) + ....
	// =>
	// quoteInvestment = (p1 + p2 + p3) * q
	// maxBuyQuantity = quoteInvestment / (p1 + p2 + p3)
	si := -1
	end := len(pins) - 1
	for i := end - numberOfSellOrders - 1; i >= 0; i-- {
		pin := pins[i]
		price := fixedpoint.Value(pin)

		// buy price greater than the last price will trigger taker order.
		if price.Compare(lastPrice) >= 0 {
			si = i

			// when profit spread is set, we count all the grid prices as buy prices
			if s.ProfitSpread.Sign() > 0 {
				totalQuotePrice = totalQuotePrice.Add(price)
			} else if i > 0 {
				// when profit spread is not set
				// we do not want to place sell order at i == 0
				// here we submit an order to convert a buy order into a sell order
				nextLowerPin := pins[i-1]
				nextLowerPrice := fixedpoint.Value(nextLowerPin)
				// requiredQuote = requiredQuote.Add(quantity.Mul(nextLowerPrice))
				totalQuotePrice = totalQuotePrice.Add(nextLowerPrice)
			}

		} else {
			// for orders that buy
			if s.ProfitSpread.IsZero() && i+1 == si {
				continue
			}

			// should never place a buy order at the upper price
			if i == end {
				continue
			}

			totalQuotePrice = totalQuotePrice.Add(price)
		}
	}

	s.logger.Infof("total quote price: %f", totalQuotePrice.Float64())
	if totalQuotePrice.Sign() > 0 && quoteInvestment.Sign() > 0 {
		quoteSideQuantity := quoteInvestment.Div(totalQuotePrice)

		s.logger.Infof("quote side quantity: %f = %f / %f", quoteSideQuantity.Float64(), quoteInvestment.Float64(), totalQuotePrice.Float64())
		if numberOfSellOrders > 0 {
			return fixedpoint.Min(quoteSideQuantity, baseQuantity), nil
		}

		return quoteSideQuantity, nil
	}

	return baseQuantity, nil
}

func (s *Strategy) newTriggerPriceHandler(ctx context.Context, session *bbgo.ExchangeSession) types.KLineCallback {
	return types.KLineWith(s.Symbol, types.Interval1m, func(k types.KLine) {
		if s.TriggerPrice.Compare(k.High) > 0 || s.TriggerPrice.Compare(k.Low) < 0 {
			return
		}

		if s.grid != nil {
			return
		}

		s.logger.Infof("the last price %f hits triggerPrice %f, opening grid", k.Close.Float64(), s.TriggerPrice.Float64())
		if err := s.openGrid(ctx, session); err != nil {
			s.logger.WithError(err).Errorf("failed to setup grid orders")
			return
		}
	})
}

func (s *Strategy) newOrderUpdateHandler(ctx context.Context, session *bbgo.ExchangeSession) func(o types.Order) {
	return func(o types.Order) {
		if s.OrderFillDelay > 0 {
			time.Sleep(s.OrderFillDelay.Duration())
		}

		s.handleOrderFilled(o)

		if s.QuantumAllocator != nil {
			s.applyQuantumAllocatorIntensity()
		}

		if s.MaxOpenOrders > 0 {
			lastPrice, err := s.getLastTradePrice(ctx, session)
			if err != nil {
				lastPrice = o.Price
			}
			s.trimExcessOpenOrders(ctx, lastPrice)
		}

		// sync the profits to redis
		bbgo.Sync(ctx, s)

		s.updateGridNumOfOrdersMetricsWithLock()
	}
}

func (s *Strategy) newStopLossPriceHandler(ctx context.Context, session *bbgo.ExchangeSession) types.KLineCallback {
	return types.KLineWith(s.Symbol, types.Interval1m, func(k types.KLine) {
		if s.StopLossPrice.Compare(k.Low) < 0 {
			return
		}

		s.logger.Infof("last low price %f hits stopLossPrice %f, closing grid", k.Low.Float64(), s.StopLossPrice.Float64())

		if err := s.CloseGrid(ctx); err != nil {
			s.logger.WithError(err).Errorf("can not close grid")
			return
		}

		base := s.Position.GetBase()
		if base.Sign() < 0 {
			return
		}

		s.logger.Infof("position base %f > 0, closing position...", base.Float64())
		if err := s.orderExecutor.ClosePosition(ctx, fixedpoint.One, "grid2:stopLoss"); err != nil {
			s.logger.WithError(err).Errorf("can not close position")
			return
		}
	})
}

// canTakeProfitClose reports whether take-profit may cancel the grid / flatten.
// Flat or dust positions are allowed (grid-only exit). Open positions must have
// positive net unrealized PnL after estimated closing fees.
func (s *Strategy) canTakeProfitClose(mark fixedpoint.Value) bool {
	return s.isProfitableCloseAt(mark)
}

// isClosingOrderSide reports whether this side reduces the current position
// (sell covers long, buy covers short). Flat → false.
func (s *Strategy) isClosingOrderSide(side types.SideType) bool {
	if s.Position == nil {
		return false
	}
	base := s.Position.GetBase()
	switch {
	case base.Sign() > 0:
		return side == types.SideTypeSell
	case base.Sign() < 0:
		return side == types.SideTypeBuy
	default:
		return false
	}
}

// applyUSDTMReverseOrderFlags marks reduce-only only for directional grids
// (LongOnly / ShortOnly). Two-sided grids must stay able to flip position, so
// reverse sells/buys are plain maker limits (makerOnly) — no ReduceOnly.
func (s *Strategy) applyUSDTMReverseOrderFlags(order types.SubmitOrder) types.SubmitOrder {
	if !s.isUSDTMFutures() || s.Position == nil {
		return order
	}
	if !s.LongOnly && !s.ShortOnly {
		return order
	}
	base := s.Position.GetBase()
	if base.IsZero() {
		return order
	}
	closing := (base.Sign() > 0 && order.Side == types.SideTypeSell) ||
		(base.Sign() < 0 && order.Side == types.SideTypeBuy)
	if !closing {
		return order
	}
	order.ReduceOnly = true
	capQty := base.Abs()
	if order.Quantity.Compare(capQty) > 0 {
		order.Quantity = s.Market.TruncateQuantity(capQty)
	}
	return order
}

// repairMissingReverseOrders places reduce-only (or naked when !LongOnly) orders
// for empty twin pins so the book again has sells above last / buys below last
// after reverse submits failed (e.g. -2019) or recover skipped duplicated fills.
func (s *Strategy) repairMissingReverseOrders(ctx context.Context) error {
	if s.grid == nil || s.orderExecutor == nil || s.session == nil || s.Position == nil {
		return nil
	}
	if s.gridStopped.Load() {
		return nil
	}

	lastPrice, err := s.getLastTradePrice(ctx, s.session)
	if err != nil || lastPrice.IsZero() {
		return err
	}

	base := s.Position.GetBase()
	remaining := base.Abs()
	pins := s.grid.Pins
	gridQty := s.QuantityOrAmount.Quantity
	if gridQty.IsZero() {
		return nil
	}

	writeCtx := s.getWriteContext(ctx)
	// Exchange query must happen before writeMutex (network I/O / callback deadlock).
	occupied, occErr := s.occupiedPinPriceSet(writeCtx)
	if occErr != nil {
		s.logger.WithError(occErr).Warn("repairMissingReverseOrders: occupancy query partial; using active book")
	}

	// Hold the write lock across active-book refresh + submit so a concurrent
	// processFilledOrder reverse cannot race into the same pin (TOCTOU).
	s.lockWriteOrders()
	defer s.unlockWriteOrders()

	if s.orderExecutor != nil {
		for k := range collectOccupiedPinPrices(s.orderExecutor.ActiveMakerOrders().Orders()) {
			occupied[k] = struct{}{}
		}
	}
	occupiedBool := make(map[string]bool, len(occupied))
	for k := range occupied {
		occupiedBool[k] = true
	}

	var toSubmit []types.SubmitOrder

	// Walk sell-keys (pins[1..]) from nearest-above-last upward so inventory
	// covers the closest sells first.
	type pinNeed struct {
		sellPrice fixedpoint.Value
		buyPrice  fixedpoint.Value
	}
	var above []pinNeed
	var below []pinNeed
	for i := 1; i < len(pins); i++ {
		sellPrice := fixedpoint.Value(pins[i])
		buyPrice := fixedpoint.Value(pins[i-1])
		if occupiedBool[sellPrice.String()] || occupiedBool[buyPrice.String()] {
			continue // twin already has a live order
		}
		n := pinNeed{sellPrice: sellPrice, buyPrice: buyPrice}
		if sellPrice.Compare(lastPrice) >= 0 {
			above = append(above, n)
		} else {
			below = append(below, n)
		}
	}

	submitOne := func(side types.SideType, price, entry, qty fixedpoint.Value, reduceOnly bool) {
		if qty.IsZero() || s.Market.IsDustQuantity(qty, price) {
			return
		}
		if !s.shouldPlaceGridOrderWithEntry(side, price, entry) {
			return
		}
		if occupiedBool[price.String()] {
			return
		}
		// Avoid ORPHAN/REARM: do not re-place same side@price shortly after it filled.
		if s.isPinSideCooling(side, price) {
			s.logger.Infof(
				"repairMissingReverseOrders: skip %s @ %s — pin side still cooling after recent fill",
				side, price.String(),
			)
			return
		}
		o := s.newGridLimitOrder(side, price, qty)
		o.ReduceOnly = reduceOnly
		if reduceOnly {
			o = s.applyUSDTMReverseOrderFlags(o)
			if o.Quantity.IsZero() || s.Market.IsDustQuantity(o.Quantity, price) {
				return
			}
		}
		toSubmit = append(toSubmit, o)
		// Reserve so later pins in this same repair pass cannot stack.
		occupiedBool[price.String()] = true
	}

	switch {
	case base.Sign() > 0:
		if s.LongOnly {
			// Directional long: inventory-backed reduce-only sells only.
			for _, n := range above {
				if remaining.Sign() <= 0 {
					break
				}
				qty := fixedpoint.Min(gridQty, remaining)
				submitOne(types.SideTypeSell, n.sellPrice, n.buyPrice, qty, true)
				remaining = remaining.Sub(qty)
			}
		} else {
			// Two-sided: every empty sell pin above last is a normal maker sell
			// (may reduce long or open short) — no ReduceOnly.
			for _, n := range above {
				submitOne(types.SideTypeSell, n.sellPrice, n.buyPrice, gridQty, false)
			}
		}
		for _, n := range below {
			submitOne(types.SideTypeBuy, n.buyPrice, n.sellPrice, gridQty, false)
		}
	case base.Sign() < 0:
		if s.ShortOnly {
			for i := len(below) - 1; i >= 0; i-- {
				n := below[i]
				if remaining.Sign() <= 0 {
					break
				}
				qty := fixedpoint.Min(gridQty, remaining)
				submitOne(types.SideTypeBuy, n.buyPrice, n.sellPrice, qty, true)
				remaining = remaining.Sub(qty)
			}
		} else {
			for i := len(below) - 1; i >= 0; i-- {
				n := below[i]
				submitOne(types.SideTypeBuy, n.buyPrice, n.sellPrice, gridQty, false)
			}
			for _, n := range above {
				submitOne(types.SideTypeSell, n.sellPrice, n.buyPrice, gridQty, false)
			}
		}
	default:
		// Flat: mirror openGrid — sells above last, buys below.
		for _, n := range above {
			submitOne(types.SideTypeSell, n.sellPrice, n.buyPrice, gridQty, false)
		}
		for _, n := range below {
			submitOne(types.SideTypeBuy, n.buyPrice, n.sellPrice, gridQty, false)
		}
	}

	if len(toSubmit) == 0 {
		return nil
	}

	s.logger.Infof("repairMissingReverseOrders: submitting %d orders (base=%s last=%s)", len(toSubmit), base.String(), lastPrice.String())
	created, err := s.submitGridOrders(writeCtx, toSubmit)
	if err != nil {
		return fmt.Errorf("repair missing reverse submit: %w", err)
	}
	s.logger.Infof("repairMissingReverseOrders: created %d/%d", len(created), len(toSubmit))
	return nil
}

// closingFeeRate is the fee rate used when judging close profitability.
// Prefer strategy FeeRate, then session maker (grid posts maker), else 0.075%.
func (s *Strategy) closingFeeRate() fixedpoint.Value {
	if s.FeeRate.Sign() > 0 {
		return s.FeeRate
	}
	if s.session != nil {
		if s.session.MakerFeeRate.Sign() > 0 {
			return s.session.MakerFeeRate
		}
		if s.session.TakerFeeRate.Sign() > 0 {
			return s.session.TakerFeeRate
		}
	}
	return fixedpoint.NewFromFloat(0.075 * 0.01)
}

// estimatedCloseFee is the quote (or Coin-M base) fee to flatten at price.
func (s *Strategy) estimatedCloseFee(price fixedpoint.Value) fixedpoint.Value {
	if s.Position == nil || price.IsZero() || price.Sign() <= 0 {
		return fixedpoint.Zero
	}
	qty := s.Position.GetBase().Abs()
	if qty.IsZero() {
		return fixedpoint.Zero
	}
	feeRate := s.closingFeeRate()
	if feeRate.IsZero() {
		return fixedpoint.Zero
	}
	// Coin-M: fee paid in base ≈ CV * qty / price * rate (matches UnrealizedProfit unit).
	if s.Market.ContractValue.Sign() > 0 {
		return s.Market.ContractValue.Mul(qty).Div(price).Mul(feeRate)
	}
	return price.Mul(qty).Mul(feeRate)
}

// netCloseProfitAt returns unrealized PnL at price minus estimated closing fee.
func (s *Strategy) netCloseProfitAt(price fixedpoint.Value) fixedpoint.Value {
	if s.Position == nil {
		return fixedpoint.Zero
	}
	return s.Position.UnrealizedProfit(price).Sub(s.estimatedCloseFee(price))
}

// isProfitableCloseAt reports whether reducing the position at price would
// realize positive PnL after estimated closing fees (strict). Flat/dust → true.
func (s *Strategy) isProfitableCloseAt(price fixedpoint.Value) bool {
	if s.Position == nil {
		return true
	}
	base := s.Position.GetBase()
	if base.IsZero() || s.Position.IsDust(price) {
		return true
	}
	return s.netCloseProfitAt(price).Sign() > 0
}

// twinEntryPriceForPin returns the opposite-side twin pin price for a grid pin
// order (sell pin → buy below; buy pin → sell above). Zero if grid/pins missing
// or price is not on the ladder.
func (s *Strategy) twinEntryPriceForPin(side types.SideType, price fixedpoint.Value) fixedpoint.Value {
	grid := s.getGrid()
	if grid == nil || len(grid.Pins) < 2 {
		return fixedpoint.Zero
	}
	for i := 1; i < len(grid.Pins); i++ {
		sell := fixedpoint.Value(grid.Pins[i])
		buy := fixedpoint.Value(grid.Pins[i-1])
		switch side {
		case types.SideTypeSell:
			if sell.Compare(price) == 0 {
				return buy
			}
		case types.SideTypeBuy:
			if buy.Compare(price) == 0 {
				return sell
			}
		}
	}
	return fixedpoint.Zero
}

// shouldPlaceGridOrder is false when the order would close/reduce the position
// at a loss after fees, or when LongOnly/ShortOnly would open the wrong side naked.
// Opening / flat sides otherwise pass — "平仓一定要盈利".
// Without a fill entry price, dirty inventory uses whole-position avgCost;
// clean inventory without entry allows the pin (avoids avgCost blocking stacked pins).
func (s *Strategy) shouldPlaceGridOrder(side types.SideType, price fixedpoint.Value) bool {
	return s.shouldPlaceGridOrderWithEntry(side, price, fixedpoint.Zero)
}

// shouldPlaceGridOrderWithEntry chooses the profit gate:
//   - clean grid + entryPrice > 0 → pin/本笔 round-trip vs entryPrice
//   - dirty / foreign / stacked-beyond-band inventory → whole-position avgCost
//   - clean + no entry (bulk place/filter) → allow (pin ladder already spaced > fee)
func (s *Strategy) shouldPlaceGridOrderWithEntry(side types.SideType, price, entryPrice fixedpoint.Value) bool {
	if s.LongOnly && side == types.SideTypeSell {
		// Sell only with long inventory — never naked short.
		if s.Position == nil || s.Position.GetBase().Sign() <= 0 {
			return false
		}
	}
	if s.ShortOnly && side == types.SideTypeBuy {
		// Buy only to cover short — never naked long.
		if s.Position == nil || s.Position.GetBase().Sign() >= 0 {
			return false
		}
	}
	if !s.isClosingOrderSide(side) {
		return true
	}
	if s.isCleanGridInventory() {
		if entryPrice.Sign() > 0 {
			return s.isProfitablePinRoundTrip(entryPrice, price, side)
		}
		return true
	}
	return s.isProfitableCloseAt(price)
}

// isCleanGridInventory reports whether the open position looks like inventory
// from this single grid ladder (use pin/本笔 profit gate) rather than foreign /
// restart-overlay / multi-grid stack (keep whole-position avgCost gate).
//
// Clean when ALL of:
//  1. flat / nil position, OR
//  2. band is configured (lower, upper, gridNumber>0) AND qty>0, AND
//  3. averageCost is inside [lowerPrice, upperPrice] (inclusive), AND
//  4. |positionBase| <= quantity * max(gridNumber-1, 1) * 2
//     (one-side full pins, with 2× slack for compound growth)
//
// Dirty (avgCost gate) when any check fails — e.g. missing band config, avgCost
// outside the grid range, or base larger than one grid can explain.
func (s *Strategy) isCleanGridInventory() bool {
	if s.Position == nil {
		return true
	}
	base := s.Position.GetBase()
	if base.IsZero() {
		return true
	}
	// Need band + size to judge; otherwise keep conservative avgCost gate.
	if s.LowerPrice.IsZero() || s.UpperPrice.IsZero() || s.GridNum <= 0 {
		return false
	}
	avg := s.Position.GetAverageCost()
	if avg.Sign() > 0 {
		if avg.Compare(s.LowerPrice) < 0 || avg.Compare(s.UpperPrice) > 0 {
			return false
		}
	}
	qty := s.QuantityOrAmount.Quantity
	if qty.Sign() <= 0 {
		return false
	}
	maxPins := s.GridNum - 1
	if maxPins < 1 {
		maxPins = 1
	}
	// Allow compound growth: up to 2x configured qty across all one-side pins.
	maxBase := qty.Mul(fixedpoint.NewFromInt(maxPins)).Mul(fixedpoint.NewFromFloat(2.0))
	if base.Abs().Compare(maxBase) > 0 {
		return false
	}
	return true
}

// isProfitablePinRoundTrip checks one grid lot: entry fill → reverse exit after fees.
// Round-trip fee ≈ 2× maker (both legs); matches industry per-level TP accounting.
func (s *Strategy) isProfitablePinRoundTrip(entryPrice, exitPrice fixedpoint.Value, closingSide types.SideType) bool {
	if entryPrice.Sign() <= 0 || exitPrice.Sign() <= 0 {
		return false
	}
	rtFee := s.closingFeeRate().Mul(fixedpoint.NewFromInt(2))
	switch closingSide {
	case types.SideTypeSell:
		// Long lot: need exit > entry * (1 + 2*fee)
		minExit := entryPrice.Mul(fixedpoint.One.Add(rtFee))
		return exitPrice.Compare(minExit) > 0
	case types.SideTypeBuy:
		// Short lot: need exit < entry * (1 - 2*fee)
		maxExit := entryPrice.Mul(fixedpoint.One.Sub(rtFee))
		return exitPrice.Compare(maxExit) < 0
	default:
		return true
	}
}

// twinPinReverseIsUnprofitableClose reports whether filling the missing reverse
// for an empty twin (key = sell pin) would close the book at a loss after fees.
// Short → reverse buy at next-lower pin; long → reverse sell at sell pin.
// Clean grids use the adjacent pin as the lot entry; dirty uses avgCost.
func (s *Strategy) twinPinReverseIsUnprofitableClose(sellPin fixedpoint.Value) bool {
	if s.Position == nil || s.grid == nil {
		return false
	}
	base := s.Position.GetBase()
	lower, hasLower := s.grid.NextLowerPin(sellPin)
	switch {
	case base.Sign() < 0:
		if !hasLower {
			return false
		}
		buyPrice := fixedpoint.Value(lower)
		if s.isCleanGridInventory() {
			// Cover short opened at sellPin by buying lower pin.
			return !s.isProfitablePinRoundTrip(sellPin, buyPrice, types.SideTypeBuy)
		}
		return !s.isProfitableCloseAt(buyPrice)
	case base.Sign() > 0:
		if s.isCleanGridInventory() {
			if !hasLower {
				return false
			}
			return !s.isProfitablePinRoundTrip(fixedpoint.Value(lower), sellPin, types.SideTypeSell)
		}
		return !s.isProfitableCloseAt(sellPin)
	default:
		return false
	}
}

func (s *Strategy) newTakeProfitHandler(ctx context.Context, session *bbgo.ExchangeSession) types.KLineCallback {
	return types.KLineWith(s.Symbol, types.Interval1m, func(k types.KLine) {
		if s.gridStopped.Load() {
			return
		}
		if s.TakeProfitPrice.Compare(k.High) > 0 {
			return
		}

		mark := k.Close
		if !s.canTakeProfitClose(mark) {
			base, avg := s.Position.GetBaseAndAverageCost()
			s.logger.Infof(
				"takeProfitPrice %s hit (high=%s) but position not profitable after fee (base=%s avgCost=%s mark=%s gross=%s fee=%s net=%s), skip close",
				s.TakeProfitPrice.String(), k.High.String(),
				base.String(), avg.String(), mark.String(),
				s.Position.UnrealizedProfit(mark).String(),
				s.estimatedCloseFee(mark).String(),
				s.netCloseProfitAt(mark).String(),
			)
			return
		}

		s.logger.Infof("last high price %f hits takeProfitPrice %f, closing grid", k.High.Float64(), s.TakeProfitPrice.Float64())

		if err := s.CloseGrid(ctx); err != nil {
			s.logger.WithError(err).Errorf("can not close grid")
			return
		}

		if s.Position.IsDust(mark) {
			return
		}

		s.logger.Infof("position base %s profitable at mark %s, closing position...", s.Position.GetBase().String(), mark.String())
		if err := s.orderExecutor.ClosePosition(ctx, fixedpoint.One, "grid2:takeProfit"); err != nil {
			s.logger.WithError(err).Errorf("can not close position")
			return
		}
	})
}

func (s *Strategy) OpenGrid(ctx context.Context) error {
	return s.openGrid(ctx, s.session)
}

// TODO: make sure the context here is the trading context or the shutdown context?
func (s *Strategy) cancelAll(ctx context.Context) error {
	session := s.session
	if session == nil {
		session = s.ExchangeSession
	}

	var err error
	if s.UseCancelAllOrdersApiWhenClose {
		err = tradingutil.UniversalCancelAllOrders(ctx, session.Exchange, s.Symbol, nil)
	} else {
		err = s.orderExecutor.GracefulCancel(ctx)
	}

	return err
}

// CloseGrid closes the grid orders
func (s *Strategy) CloseGrid(ctx context.Context) error {
	s.lockWriteOrders()
	s.logger.Infof("closing %s grid", s.Symbol)
	if s.cancelWrite != nil {
		s.cancelWrite()
	}

	defer s.EmitGridClosed()

	// now we can cancel the open orders
	s.logger.Infof("canceling grid orders...")

	err := s.cancelAll(ctx)
	s.unlockWriteOrders()

	// Mark stopped before clearing grid so periodic recover cannot rebuild from
	// historical fills and re-open positions after TP/SL/shutdown.
	s.gridStopped.Store(true)

	// free the grid object
	s.setGrid(nil)
	s.updateGridNumOfOrdersMetricsWithLock()

	// store the grid into persistence if we wanna get the profit or positions after the grid is closed
	bbgo.Sync(ctx, s)

	return err
}

func (s *Strategy) newGrid() *grid2types.Grid {
	grid := grid2types.NewGrid(s.LowerPrice, s.UpperPrice, fixedpoint.NewFromInt(s.GridNum), s.Market.TickSize)
	grid.CalculateArithmeticPins()
	return grid
}

// openGrid
// 1) if quantity or amount is set, we should use quantity/amount directly instead of using investment amount to calculate.
// 2) if baseInvestment, quoteInvestment is set, then we should calculate the quantity from the given base investment and quote investment.
func (s *Strategy) openGrid(ctx context.Context, session *bbgo.ExchangeSession) error {
	// grid object guard
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.grid != nil {
		return nil
	}

	// Intentional (re)open clears the CloseGrid stop latch so recover can run again.
	s.gridStopped.Store(false)

	lastPrice, err := s.getLastTradePrice(ctx, session)
	if err != nil {
		err2 := errors.Wrap(err, "unable to get the last trade price")
		s.EmitGridError(err2)
		return err2
	}

	if s.QuantumAllocator != nil {
		if err := s.applyQuantumAllocatorRange(session, lastPrice); err != nil {
			s.EmitGridError(err)
			return err
		}
		s.applyQuantumAllocatorIntensity()
	}

	grid := s.newGrid()
	s.grid = grid
	// Any failure before orders are live must clear s.grid; otherwise the
	// "if s.grid != nil { return nil }" guard blocks every later reopen and
	// leaves a naked exchange position after deploy cancel+failed open.
	abortOpen := func(err error) error {
		s.grid = nil
		if err != nil {
			s.EmitGridError(err)
		}
		return err
	}
	s.logger.Info("OPENING GRID: ", s.grid.String())

	if s.BaseGridNum > 0 {
		sell1 := fixedpoint.Value(s.grid.Pins[len(s.grid.Pins)-1-s.BaseGridNum])
		lastPrice = sell1.Sub(s.Market.TickSize)
	}

	// check if base and quote are enough
	var totalBase = fixedpoint.Zero
	var totalQuote = fixedpoint.Zero

	baseBalance, ok := session.Account.Balance(s.Market.BaseCurrency)
	if ok {
		totalBase = baseBalance.Available
	}

	quoteBalance, ok := session.Account.Balance(s.Market.QuoteCurrency)
	if ok {
		totalQuote = quoteBalance.Available
	}

	// shift 1 grid because we will start from the buy order
	// if the buy order is filled, then we will submit another sell order at the higher grid.
	if s.isCoinM() {
		if err2 := s.validateCoinM(); err2 != nil {
			return abortOpen(err2)
		}
		// Prefer BaseInvestment as margin budget when configured.
		marginBudget := totalBase
		if !s.BaseInvestment.IsZero() {
			if s.BaseInvestment.Compare(totalBase) > 0 {
				return abortOpen(fmt.Errorf("coin-m baseInvestment %f > available base %f %s",
					s.BaseInvestment.Float64(), totalBase.Float64(), s.Market.BaseCurrency))
			}
			marginBudget = s.BaseInvestment
		}
		if _, err2 := s.checkRequiredInvestmentByQuantityCoinM(
			marginBudget, s.QuantityOrAmount.Quantity, lastPrice, s.grid.Pins,
		); err2 != nil {
			return abortOpen(err2)
		}
		totalBase = marginBudget
	} else if s.QuantityOrAmount.IsSet() {
		if quantity := s.QuantityOrAmount.Quantity; !quantity.IsZero() {
			if _, _, err2 := s.checkRequiredInvestmentByQuantity(totalBase, totalQuote, s.QuantityOrAmount.Quantity, lastPrice, s.grid.Pins); err2 != nil {
				// USDT-M: existing position already locks margin; generateUSDTMGridOrders
				// can still place a partial book within available. Hard-failing here
				// after deploy cancel left DOGE naked with 0 orders.
				if s.isUSDTMFutures() {
					s.logger.WithError(err2).Warnf(
						"grid investment check failed; continuing with available-margin pin placement (avail quote=%s)",
						totalQuote.String(),
					)
				} else {
					s.logger.WithError(err2).Errorf("grid investment check failed")
					return abortOpen(err2)
				}
			}
		}
		if amount := s.QuantityOrAmount.Amount; !amount.IsZero() {
			if _, _, err2 := s.checkRequiredInvestmentByAmount(totalBase, totalQuote, amount, lastPrice, s.grid.Pins); err2 != nil {
				if s.isUSDTMFutures() {
					s.logger.WithError(err2).Warnf(
						"grid amount investment check failed; continuing with available-margin pin placement (avail quote=%s)",
						totalQuote.String(),
					)
				} else {
					return abortOpen(err2)
				}
			}
		}
	} else {
		// calculate the quantity from the investment configuration
		if !s.BaseInvestment.IsZero() {
			quantity, err2 := s.calculateBaseQuoteInvestmentQuantity(s.QuoteInvestment, s.BaseInvestment, lastPrice, s.grid.Pins)
			if err2 != nil {
				return abortOpen(err2)
			}

			s.QuantityOrAmount.Quantity = quantity

		} else if !s.QuoteInvestment.IsZero() {
			quantity, err2 := s.calculateQuoteInvestmentQuantity(s.QuoteInvestment, lastPrice, s.grid.Pins)
			if err2 != nil {
				return abortOpen(err2)
			}

			s.QuantityOrAmount.Quantity = quantity
		}
	}

	// if base investment and quote investment is set, when we should check if the
	// investment configuration is valid with the current balances
	if !s.isCoinM() && !s.BaseInvestment.IsZero() && !s.QuoteInvestment.IsZero() {
		if s.BaseInvestment.Compare(totalBase) > 0 {
			return abortOpen(fmt.Errorf("baseInvestment setup %f is greater than the total base balance %f", s.BaseInvestment.Float64(), totalBase.Float64()))
		}
		if s.QuoteInvestment.Compare(totalQuote) > 0 {
			return abortOpen(fmt.Errorf("quoteInvestment setup %f is greater than the total quote balance %f", s.QuoteInvestment.Float64(), totalQuote.Float64()))
		}
	}

	var submitOrders []types.SubmitOrder

	if s.isCoinM() {
		submitOrders, err = s.generateCoinMGridOrders(totalBase, lastPrice)
	} else if !s.BaseInvestment.IsZero() || !s.QuoteInvestment.IsZero() {
		submitOrders, err = s.generateGridOrders(s.QuoteInvestment, s.BaseInvestment, lastPrice)
	} else {
		submitOrders, err = s.generateGridOrders(totalQuote, totalBase, lastPrice)
	}

	if err != nil {
		s.logger.WithError(err).Errorf("generateGridOrders failed")
		return abortOpen(err)
	}
	if len(submitOrders) == 0 {
		return abortOpen(fmt.Errorf("generateGridOrders produced 0 orders (avail quote=%s); not marking grid open", totalQuote.String()))
	}

	if s.QuantumAllocator != nil {
		submitOrders = s.filterQuantumSideBias(submitOrders, lastPrice)
	}
	submitOrders = s.filterGridSubmitOrders(submitOrders, lastPrice)
	if len(submitOrders) == 0 {
		return abortOpen(fmt.Errorf("no grid orders left after filters (avail quote=%s); not marking grid open", totalQuote.String()))
	}
	if !s.TakeProfitRatio.IsZero() {
		// Prefer live mid when inside the band; otherwise use grid midpoint so a
		// below-band open does not immediately trip a small takeProfitRatio.
		if lastPrice.Compare(s.LowerPrice) >= 0 && lastPrice.Compare(s.UpperPrice) <= 0 {
			s.takeProfitAnchor = lastPrice
		} else {
			s.takeProfitAnchor = s.LowerPrice.Add(s.UpperPrice).Div(fixedpoint.NewFromInt(2))
		}
		s.logger.Infof("takeProfitRatio %s anchored at %s (target %s)",
			s.TakeProfitRatio.Percentage(),
			s.takeProfitAnchor.String(),
			s.takeProfitAnchor.Mul(fixedpoint.One.Add(s.TakeProfitRatio)).String(),
		)
	}

	s.debugGridOrders(submitOrders, lastPrice)

	writeCtx := s.getWriteContext(ctx)

	// Release s.mu before network I/O. Holding it across submit/Sync deadlocks
	// when order callbacks or persistence try to take the same lock.
	s.mu.Unlock()
	defer s.mu.Lock()

	// Defense in depth: never place on a pin price that already has an open order,
	// even if recover was skipped or failed.
	if !bbgo.IsBackTesting {
		filtered, errOcc := s.excludeOccupiedPinOrders(writeCtx, session, submitOrders)
		if errOcc != nil {
			s.logger.WithError(errOcc).Warnf("unable to query open orders before openGrid; proceeding without occupancy filter")
		} else {
			submitOrders = filtered
		}
	}

	s.lockWriteOrders()
	createdOrders, err2 := s.submitGridOrders(writeCtx, submitOrders)
	s.unlockWriteOrders()
	if err2 != nil {
		s.EmitGridError(err2)
		if len(createdOrders) == 0 {
			// clear grid so a later open can retry
			s.mu.Lock()
			s.grid = nil
			s.mu.Unlock()
			return err2
		}
		// Partial book is live (e.g. nearer sells ok, far pin -2019). Keep
		// grid and repair empty twins instead of wiping.
		s.logger.WithError(err2).Warnf(
			"openGrid partial submit (%d/%d created); keeping grid and repairing missing pins",
			len(createdOrders), len(submitOrders),
		)
	}

	// try to always emit grid ready
	defer s.EmitGridReady()

	// update the number of orders to metrics
	baseLabels := s.getPrometheusLabels()
	metricsGridNumOfOrders.With(baseLabels).Set(float64(len(createdOrders)))

	var orderIds []uint64

	for _, order := range createdOrders {
		orderIds = append(orderIds, order.OrderID)

		s.logger.Info(order.String())
	}

	sort.Slice(orderIds, func(i, j int) bool {
		return orderIds[i] < orderIds[j]
	})

	if len(orderIds) > 0 {
		s.GridProfitStats.InitialOrderID = orderIds[0]
		bbgo.Sync(ctx, s)
	}

	if err2 == nil {
		s.logger.Infof("ALL GRID ORDERS SUBMITTED")
	}

	if errRepair := s.repairMissingReverseOrders(writeCtx); errRepair != nil {
		s.logger.WithError(errRepair).Warn("repairMissingReverseOrders after openGrid failed")
	}

	s.updateGridNumOfOrdersMetrics(grid)
	return nil
}

func (s *Strategy) updateFilledOrderMetrics(order types.Order) {
	labels := s.newPrometheusLabels()
	labels["side"] = order.Side.String()
	metricsGridFilledOrderPrice.With(labels).Set(order.Price.Float64())
}

func (s *Strategy) updateGridNumOfOrdersMetricsWithLock() {
	if s.mu.TryLock() {
		grid := s.grid
		s.mu.Unlock()
		s.updateGridNumOfOrdersMetrics(grid)
	} else {
		s.logger.Warnf("updateGridNumOfOrdersMetricsWithLock: failed to acquire the lock to update metrics")
	}
}

func (s *Strategy) updateGridNumOfOrdersMetrics(grid *grid2types.Grid) {
	baseLabels := s.getPrometheusLabels()
	makerOrders := s.orderExecutor.ActiveMakerOrders()
	numOfOrders := makerOrders.NumOfOrders()
	metricsGridNumOfOrders.With(baseLabels).Set(float64(numOfOrders))
	metricsGridLowerPrice.With(baseLabels).Set(s.LowerPrice.Float64())
	metricsGridUpperPrice.With(baseLabels).Set(s.UpperPrice.Float64())
	metricsGridQuoteInvestment.With(baseLabels).Set(s.QuoteInvestment.Float64())
	metricsGridBaseInvestment.With(baseLabels).Set(s.BaseInvestment.Float64())

	if grid != nil {
		gridNum := grid.Size.Int()
		metricsGridNum.With(baseLabels).Set(float64(gridNum))
		numOfMissingOrders := gridNum - 1 - numOfOrders
		metricsGridNumOfMissingOrders.With(baseLabels).Set(float64(numOfMissingOrders))

		var numOfOrdersWithCorrectPrice int
		priceSet := make(map[fixedpoint.Value]struct{})
		for _, order := range makerOrders.Orders() {
			// filter out duplicated prices
			if _, ok := priceSet[order.Price]; ok {
				continue
			}
			priceSet[order.Price] = struct{}{}

			if grid.HasPin(grid2types.Pin(order.Price)) {
				numOfOrdersWithCorrectPrice++
			}
		}
		numOfMissingOrdersWithCorrectPrice := gridNum - 1 - numOfOrdersWithCorrectPrice
		metricsGridNumOfOrdersWithCorrectPrice.With(baseLabels).Set(float64(numOfOrdersWithCorrectPrice))
		metricsGridNumOfMissingOrdersWithCorrectPrice.With(baseLabels).Set(float64(numOfMissingOrdersWithCorrectPrice))
	}
}

func (s *Strategy) generateGridOrders(totalQuote, totalBase, lastPrice fixedpoint.Value) ([]types.SubmitOrder, error) {
	if s.isCoinM() {
		return s.generateCoinMGridOrders(totalBase, lastPrice)
	}
	if s.isUSDTMFutures() {
		return s.generateUSDTMGridOrders(totalQuote, totalBase, lastPrice)
	}

	var pins = s.grid.Pins
	var usedBase = fixedpoint.Zero
	var usedQuote = fixedpoint.Zero
	var submitOrders []types.SubmitOrder

	// si is for sell order price index
	var si = len(pins)
	for i, pin := range slices.Backward(pins) {

		price := fixedpoint.Value(pin)
		sellPrice := price

		// when profitSpread is set, the sell price is shift upper with the given spread
		if s.ProfitSpread.Sign() > 0 {
			sellPrice = sellPrice.Add(s.ProfitSpread)
		}

		quantity := s.QuantityOrAmount.Quantity
		if quantity.IsZero() {
			quantity = s.QuantityOrAmount.Amount.Div(price)
		}

		placeSell := price.Compare(lastPrice) >= 0

		// override the relative price position for sell order if BaseGridNum is defined
		if s.BaseGridNum > 0 {
			placeSell = i >= len(pins)-1-s.BaseGridNum
		}

		if placeSell {
			si = i

			// do not place sell order when i == 0 (the bottom of grid)
			if i == 0 {
				continue
			}

			if usedBase.Add(quantity).Compare(totalBase) <= 0 {
				submitOrders = append(submitOrders, s.newGridLimitOrder(types.SideTypeSell, sellPrice, quantity))
				usedBase = usedBase.Add(quantity)
			} else {
				// Spot: no base to sell — place a buy at the next lower pin.
				nextPin := pins[i-1]
				nextPrice := fixedpoint.Value(nextPin)
				submitOrders = append(submitOrders, s.newGridLimitOrder(types.SideTypeBuy, nextPrice, quantity))
				quoteQuantity := quantity.Mul(nextPrice)

				// because the precision issue, we need to round up quote quantity and add it into used quote
				// e.g. quote we calculate : 8888.85, but it may lock 8888.9 due to their precision.
				roundUpQuoteQuantity := quoteQuantity.Round(s.Market.PricePrecision, fixedpoint.Up)
				usedQuote = usedQuote.Add(roundUpQuoteQuantity)
			}
		} else {
			// if price spread is not enabled, and we have already placed a sell order index on the top of this price,
			// then we should skip
			if s.ProfitSpread.IsZero() && i+1 == si {
				continue
			}

			// should never place a buy order at the upper price
			if i == len(pins)-1 {
				continue
			}

			// ShortOnly: buys only flatten shorts — skip when flat/long (no naked long).
			if s.ShortOnly && (s.Position == nil || s.Position.GetBase().Sign() >= 0) {
				continue
			}

			quoteQuantity := quantity.Mul(price)

			// because the precision issue, we need to round up quote quantity and add it into used quote
			// e.g. quote we calculate : 8888.85, but it may lock 8888.9 due to their precision.
			roundUpQuoteQuantity := quoteQuantity.Round(s.Market.PricePrecision, fixedpoint.Up)
			if usedQuote.Add(roundUpQuoteQuantity).Compare(totalQuote) > 0 {
				if i > 0 {
					return nil, fmt.Errorf("used quote %f > total quote %f, this should not happen", usedQuote.Add(quoteQuantity).Float64(), totalQuote.Float64())
				} else {
					restQuote := totalQuote.Sub(usedQuote)
					quantity = restQuote.Div(price).Round(s.Market.VolumePrecision, fixedpoint.Down)
					if s.Market.MinQuantity.Compare(quantity) > 0 {
						return nil, fmt.Errorf("the round down quantity (%s) is less than min quantity (%s), we cannot place this order", quantity, s.Market.MinQuantity)
					}
				}
			}

			submitOrders = append(submitOrders, s.newGridLimitOrder(types.SideTypeBuy, price, quantity))
			usedQuote = usedQuote.Add(roundUpQuoteQuantity)
		}
	}

	return submitOrders, nil
}

// generateUSDTMGridOrders builds the USDT-M twin ladder.
//
// Two-sided (!LongOnly): plain maker sells above last + buys below (no ReduceOnly —
// fills may reduce or flip short). LongOnly: inventory-backed ReduceOnly sells only.
// Sells are nearest-above-last first so mid pins win when IM is tight.
func (s *Strategy) generateUSDTMGridOrders(totalQuote, totalBase, lastPrice fixedpoint.Value) ([]types.SubmitOrder, error) {
	pins := s.grid.Pins
	if len(pins) < 2 {
		return nil, fmt.Errorf("usdt-m: grid needs at least 2 pins")
	}

	quantity := s.QuantityOrAmount.Quantity
	amountMode := quantity.IsZero()

	inv := totalBase
	if s.Position != nil && s.Position.GetBase().Sign() > 0 {
		pos := s.Position.GetBase()
		if pos.Compare(inv) > 0 {
			inv = pos
		}
	}
	remainingInv := inv
	usedQuote := fixedpoint.Zero

	type sellPin struct {
		idx   int
		price fixedpoint.Value
	}
	var sells []sellPin
	for i := 1; i < len(pins); i++ {
		price := fixedpoint.Value(pins[i])
		placeSell := price.Compare(lastPrice) >= 0
		if s.BaseGridNum > 0 {
			placeSell = i >= len(pins)-1-s.BaseGridNum
		}
		if !placeSell {
			continue
		}
		sellPrice := price
		if s.ProfitSpread.Sign() > 0 {
			sellPrice = sellPrice.Add(s.ProfitSpread)
		}
		sells = append(sells, sellPin{idx: i, price: sellPrice})
	}

	qtyAt := func(price fixedpoint.Value) fixedpoint.Value {
		if amountMode {
			return s.QuantityOrAmount.Amount.Div(price)
		}
		return quantity
	}

	var sellOrders []types.SubmitOrder
	var buys []types.SubmitOrder

	if s.LongOnly {
		// Directional: only reduce-only sells up to inventory; leftover → twin buy.
		covered := make(map[int]bool, len(sells))
		for _, sp := range sells {
			if remainingInv.Sign() <= 0 {
				break
			}
			q := qtyAt(sp.price)
			q = fixedpoint.Min(q, remainingInv)
			q = s.Market.TruncateQuantity(q)
			if q.IsZero() || s.Market.IsDustQuantity(q, sp.price) {
				break
			}
			o := s.newGridLimitOrder(types.SideTypeSell, sp.price, q)
			o.ReduceOnly = true
			sellOrders = append(sellOrders, o)
			remainingInv = remainingInv.Sub(q)
			covered[sp.idx] = true
		}
		for _, sp := range sells {
			if covered[sp.idx] {
				continue
			}
			nextPrice := fixedpoint.Value(pins[sp.idx-1])
			bq := qtyAt(nextPrice)
			quoteQuantity := bq.Mul(nextPrice)
			if s.Leverage.Sign() > 0 {
				quoteQuantity = quoteQuantity.Div(s.leverageOrOne())
			}
			usedQuote = usedQuote.Add(quoteQuantity.Round(s.Market.PricePrecision, fixedpoint.Up))
			buys = append(buys, s.newGridLimitOrder(types.SideTypeBuy, nextPrice, bq))
		}
	} else {
		// Two-sided: full-size maker sells (no ReduceOnly), nearest-first.
		for _, sp := range sells {
			q := qtyAt(sp.price)
			q = s.Market.TruncateQuantity(q)
			if q.IsZero() || s.Market.IsDustQuantity(q, sp.price) {
				continue
			}
			quoteQuantity := q.Mul(sp.price)
			if s.Leverage.Sign() > 0 {
				quoteQuantity = quoteQuantity.Div(s.leverageOrOne())
			}
			roundUpQuoteQuantity := quoteQuantity.Round(s.Market.PricePrecision, fixedpoint.Up)
			if usedQuote.Add(roundUpQuoteQuantity).Compare(totalQuote) > 0 {
				s.logger.Warnf(
					"usdt-m: skip sell @ %s qty=%s (quote margin %s + %s > available %s)",
					sp.price.String(), q.String(), usedQuote.String(), roundUpQuoteQuantity.String(), totalQuote.String(),
				)
				continue
			}
			sellOrders = append(sellOrders, s.newGridLimitOrder(types.SideTypeSell, sp.price, q))
			usedQuote = usedQuote.Add(roundUpQuoteQuantity)
		}
	}

	lowestSellIdx := len(pins)
	for _, sp := range sells {
		if sp.idx < lowestSellIdx {
			lowestSellIdx = sp.idx
		}
	}

	for i := lowestSellIdx - 1; i >= 0; i-- {
		if i == len(pins)-1 {
			continue
		}
		if s.ProfitSpread.IsZero() && i+1 == lowestSellIdx {
			continue
		}
		if s.ShortOnly && (s.Position == nil || s.Position.GetBase().Sign() >= 0) {
			continue
		}
		price := fixedpoint.Value(pins[i])
		q := qtyAt(price)
		quoteQuantity := q.Mul(price)
		// Match sell-side / checkRequiredInvestmentByQuantity: available is margin, not notional.
		if s.Leverage.Sign() > 0 {
			quoteQuantity = quoteQuantity.Div(s.leverageOrOne())
		}
		roundUpQuoteQuantity := quoteQuantity.Round(s.Market.PricePrecision, fixedpoint.Up)
		if usedQuote.Add(roundUpQuoteQuantity).Compare(totalQuote) > 0 {
			s.logger.Warnf(
				"usdt-m: skip buy @ %s qty=%s (quote margin %s + %s > available %s)",
				price.String(), q.String(), usedQuote.String(), roundUpQuoteQuantity.String(), totalQuote.String(),
			)
			continue
		}
		buys = append(buys, s.newGridLimitOrder(types.SideTypeBuy, price, q))
		usedQuote = usedQuote.Add(roundUpQuoteQuantity)
	}

	// Prefer the closing side first so IM goes to covering the book:
	// long → sells first; short → buys first; flat → sells then buys.
	submitOrders := make([]types.SubmitOrder, 0, len(sellOrders)+len(buys))
	if s.Position != nil && s.Position.GetBase().Sign() < 0 {
		submitOrders = append(submitOrders, buys...)
		submitOrders = append(submitOrders, sellOrders...)
	} else {
		submitOrders = append(submitOrders, sellOrders...)
		submitOrders = append(submitOrders, buys...)
	}
	return submitOrders, nil
}

func (s *Strategy) clearOpenOrders(ctx context.Context, session *bbgo.ExchangeSession) error {
	// Clear only grid pin LIMIT orders. On Binance futures, QueryOpenOrders
	// also returns open algo/conditional TPs and stops — leave those alone so
	// manual reduce-only protection survives enable=false / restart.
	openOrders, err := retry.QueryOpenOrdersUntilSuccessful(ctx, session.Exchange, s.Symbol)
	if err != nil {
		return err
	}

	gridOrders := s.filterStrategyGridPinOpenOrders(openOrders)
	skipped := len(openOrders) - len(gridOrders)
	if skipped > 0 {
		s.logger.Infof(
			"%s: clearOpenOrders: cancelling %d grid pin order(s), keeping %d non-grid order(s) (TP/SL/algo/foreign)",
			s.Symbol, len(gridOrders), skipped,
		)
	}
	if len(gridOrders) == 0 {
		return nil
	}

	return retry.CancelOrdersUntilSuccessful(ctx, session.Exchange, gridOrders...)
}

func (s *Strategy) getLastTradePrice(ctx context.Context, session *bbgo.ExchangeSession) (fixedpoint.Value, error) {
	if bbgo.IsBackTesting {
		price, ok := session.LastPrice(s.Symbol)
		if !ok {
			return fixedpoint.Zero, fmt.Errorf("last price of %s not found", s.Symbol)
		}

		return price, nil
	}

	ticker, err := session.Exchange.QueryTicker(ctx, s.Symbol)
	if err != nil {
		return fixedpoint.Zero, fmt.Errorf("ticker price not found: %w", err)
	}

	if !ticker.Last.IsZero() {
		return ticker.Last, nil
	}

	// fallback to buy price
	return ticker.Buy, nil
}

func calculateMinimalQuoteInvestment(market types.Market, grid *grid2types.Grid) fixedpoint.Value {
	// upperPrice for buy order
	lowerPrice := grid.LowerPrice
	minQuantity := fixedpoint.Max(market.MinNotional.Div(lowerPrice), market.MinQuantity)

	var pins = grid.Pins
	var totalQuote = fixedpoint.Zero
	for i := len(pins) - 2; i >= 0; i-- {
		pin := pins[i]
		price := fixedpoint.Value(pin)

		// TODO: should we round the quote here before adding?
		totalQuote = totalQuote.Add(price.Mul(minQuantity))
	}

	return totalQuote
}

func (s *Strategy) checkMinimalQuoteInvestment(grid *grid2types.Grid) error {
	minimalQuoteInvestment := calculateMinimalQuoteInvestment(s.Market, grid)
	if s.QuoteInvestment.Compare(minimalQuoteInvestment) <= 0 {
		return fmt.Errorf("need at least %f %s for quote investment, %f %s given",
			minimalQuoteInvestment.Float64(),
			s.Market.QuoteCurrency,
			s.QuoteInvestment.Float64(),
			s.Market.QuoteCurrency)
	}
	return nil
}

func (s *Strategy) setGrid(grid *grid2types.Grid) {
	s.mu.Lock()
	s.grid = grid
	s.mu.Unlock()
}

// excludeOccupiedPinOrders drops submit orders whose price already has an open
// order on the exchange or in the local active book, so openGrid cannot stack pins.
func (s *Strategy) excludeOccupiedPinOrders(
	ctx context.Context, session *bbgo.ExchangeSession, orders []types.SubmitOrder,
) ([]types.SubmitOrder, error) {
	if len(orders) == 0 {
		return orders, nil
	}

	var active []types.Order
	if s.orderExecutor != nil {
		active = s.orderExecutor.ActiveMakerOrders().Orders()
	}

	openOrders, err := session.Exchange.QueryOpenOrders(ctx, s.Symbol)
	if err != nil {
		occupied := collectOccupiedPinPrices(active)
		filtered, skipped := filterSubmitOrdersByOccupiedPins(orders, occupied)
		if skipped > 0 {
			s.logger.Warnf(
				"skipping %d/%d openGrid submit orders that collide with active-book pins (exchange query failed)",
				skipped, len(orders),
			)
		}
		return filtered, err
	}

	occupied := collectOccupiedPinPrices(active, s.filterStrategyGridPinOpenOrders(openOrders))
	filtered, skipped := filterSubmitOrdersByOccupiedPins(orders, occupied)
	if skipped > 0 {
		s.logger.Warnf(
			"skipping %d/%d openGrid submit orders that collide with existing open order prices",
			skipped, len(orders),
		)
	}
	return filtered, nil
}

func (s *Strategy) getGrid() *grid2types.Grid {
	s.mu.Lock()
	grid := s.grid
	s.mu.Unlock()
	return grid
}

// scanMissingPinPrices finds the missing grid order prices
// this is currently only used for debugging
type PriceMap map[string]fixedpoint.Value

func scanMissingPinPrices(orderBook *bbgo.ActiveOrderBook, pins []grid2types.Pin) PriceMap {
	// Add all open orders to the local order book
	gridPrices := make(PriceMap)
	missingPrices := make(PriceMap)
	for _, pin := range pins {
		price := fixedpoint.Value(pin)
		gridPrices[price.String()] = price
		existingOrder := orderBook.Lookup(func(o types.Order) bool {
			return o.Price.Compare(price) == 0
		})
		if existingOrder == nil {
			missingPrices[price.String()] = price
		}
	}

	return missingPrices
}

func (s *Strategy) newPrometheusLabels() prometheus.Labels {
	labels := prometheus.Labels{
		"exchange": "default",
		"symbol":   s.Symbol,
	}

	if s.session != nil {
		labels["exchange"] = s.session.Name
	}

	if s.PrometheusLabels == nil {
		return labels
	}

	return mergeLabels(s.PrometheusLabels, labels)
}

func (s *Strategy) CleanUp(ctx context.Context) error {
	s.lockWriteOrders()
	defer s.unlockWriteOrders()

	_ = s.Initialize()

	s.logger.Infof("cleaning up %s grid", s.Symbol)

	if s.cancelWrite != nil {
		s.cancelWrite()
	}

	if s.ExchangeSession != nil {
		s.session = s.ExchangeSession
	}

	defer s.EmitGridClosed()
	return s.cancelAll(ctx)
}

func (s *Strategy) getWriteContext(fallbackCtxList ...context.Context) context.Context {
	if s.writeCtx != nil {
		return s.writeCtx
	}

	for _, c := range fallbackCtxList {
		if c != nil {
			return c
		}
	}

	if s.tradingCtx != nil {
		return s.tradingCtx
	}

	// final fallback to context background
	return context.Background()
}

func (s *Strategy) Run(ctx context.Context, _ bbgo.OrderExecutor, session *bbgo.ExchangeSession) error {
	s.session = session
	if s.logger == nil {
		s.logger = log.WithFields(s.LogFields)
	}

	if !s.isEnabled() {
		s.logger.Warnf(
			"%s: enable=false — grid will not open or recover; cancelling grid pin orders only (keeping TP/SL/algo)",
			s.Symbol,
		)
		if err := s.clearOpenOrders(ctx, session); err != nil {
			s.logger.WithError(err).Errorf("%s: failed to cancel grid pin orders while disabled", s.Symbol)
		}
		return nil
	}

	instanceID := s.InstanceID()

	// allocate a context for write operation (submitting orders)
	s.tradingCtx = ctx
	s.writeCtx, s.cancelWrite = context.WithCancel(ctx)

	s.applyCoinMDefaults()

	// newPrometheusLabels requires session.Name to setup the exchange label
	s.mergedPrometheusLabels = s.newPrometheusLabels()

	if err := s.validateCoinM(); err != nil {
		return err
	}

	if service, ok := session.Exchange.(types.ExchangeOrderQueryService); ok {
		s.orderQueryService = service
	}

	if s.OrderGroupID == 0 {
		s.OrderGroupID = util.FNV32(instanceID) % math.MaxInt32
	}

	if s.AutoRange != nil {
		iw := types.IntervalWindow{Interval: s.AutoRange.Interval(), Window: s.AutoRange.Num}
		s.UpperPrice, s.LowerPrice = autoRangeFromPivots(session.Indicators(s.Symbol), iw)
		s.logger.Infof("autoRange is enabled, using pivot high %f and pivot low %f", s.UpperPrice.Float64(), s.LowerPrice.Float64())
	}

	if err := s.applyAutoBollinger(session); err != nil {
		return err
	}

	if s.QuantumAllocator != nil {
		s.QuantumAllocator.defaults()
		// Prefer live last price for quantum range; fall back later in openGrid if needed.
		if mid, err := s.getLastTradePrice(ctx, session); err == nil && !mid.IsZero() {
			if err := s.applyQuantumAllocatorRange(session, mid); err != nil {
				return err
			}
		}
		s.applyQuantumAllocatorIntensity()
	}

	s.logger.Infof("market info: %+v", s.Market)

	if s.ProfitSpread.Sign() > 0 {
		s.ProfitSpread = s.Market.TruncatePrice(s.ProfitSpread)
	}

	s.logger.Infof("persistence ttl: %s", s.PersistenceTTL.Duration())

	if s.GridProfitStats == nil {
		s.GridProfitStats = NewGridProfitStats(s.Market)
	}
	s.GridProfitStats.SetTTL(s.PersistenceTTL.Duration())

	if s.Position == nil {
		s.Position = types.NewPositionFromMarket(s.Market)
	}
	s.Position.SetTTL(s.PersistenceTTL.Duration())

	// initialize and register prometheus metrics
	if s.PrometheusLabels != nil {
		initMetrics(labelKeys(s.PrometheusLabels))
	} else {
		initMetrics(nil)
	}
	registerMetrics()

	if s.ResetPositionWhenStart {
		s.Position.Reset()
	}
	// Futures: after optional reset, seed Base/AverageCost from exchange positionRisk
	// so closing fills are detected and Slack realizedPnl is attributed to the right side.
	if err := s.syncPositionFromExchange(ctx); err != nil {
		s.logger.WithError(err).Warnf("sync position from exchange failed; USDT-M profit may miss closing fills until tape rebuilds")
	}

	// we need to check the minimal quote investment here, because we need the market info
	// Coin-M uses base margin + fixed contracts — skip quote investment checks.
	if !s.isCoinM() && s.QuoteInvestment.Sign() > 0 {
		grid := s.newGrid()
		if err := s.checkMinimalQuoteInvestment(grid); err != nil {
			if s.StopIfLessThanMinimalQuoteInvestment {
				s.logger.WithError(err).Errorf("check minimal quote investment failed, market info: %+v", s.Market)
				return err
			} else {
				// if no, just warning
				s.logger.WithError(err).Warnf("minimal quote investment may be not enough, market info: %+v", s.Market)
			}
		}
	}

	s.historicalTrades = core.NewTradeStore()
	s.historicalTrades.SetPruneEnabled(true)
	s.historicalTrades.BindStream(session.UserDataStream)

	orderExecutor := bbgo.NewGeneralOrderExecutor(session, s.Symbol, ID, instanceID, s.Position)
	orderExecutor.SetLogger(s.logger)
	orderExecutor.BindEnvironment(s.Environment)
	orderExecutor.Bind()
	orderExecutor.TradeCollector().OnTrade(func(trade types.Trade, _, _ fixedpoint.Value) {
		s.GridProfitStats.AddTrade(trade)
		// Prefer exchange realizedPnl (REST) / rp (WS) over Position avg-cost for Slack.
		if trade.OrderID != 0 && trade.PnL.Valid {
			s.addOrderExchangeRealized(trade.OrderID, fixedpoint.NewFromFloat(trade.PnL.Float64))
		}
	})
	// Fallback: accumulate Position avg-cost PnL when exchange realizedPnl is absent.
	orderExecutor.TradeCollector().OnProfit(func(trade types.Trade, profit *types.Profit) {
		if profit == nil || trade.OrderID == 0 {
			return
		}
		s.addOrderPositionProfit(trade.OrderID, profit.Profit)
	})
	orderExecutor.TradeCollector().OnPositionUpdate(func(position *types.Position) {
		bbgo.Sync(ctx, s)
	})
	orderExecutor.ActiveMakerOrders().OnFilled(s.newOrderUpdateHandler(ctx, session))
	orderExecutor.SetMaxRetries(5)

	if s.logger != nil {
		orderExecutor.SetLogger(s.logger)
	}

	s.orderExecutor = orderExecutor

	s.OnGridProfit(func(stats *GridProfitStats, profit *GridProfit) {
		if profit != nil {
			bbgo.Notify(profit)
		}
		bbgo.Notify(stats)
	})

	s.OnGridProfit(func(stats *GridProfitStats, profit *GridProfit) {
		labels := s.getPrometheusLabels()
		metricsGridProfit.With(labels).Set(stats.TotalQuoteProfit.Float64())
	})

	bbgo.OnShutdown(ctx, func(ctx context.Context, wg *sync.WaitGroup) {
		defer wg.Done()

		if s.cancelWrite != nil {
			s.cancelWrite()
		}

		if s.KeepOrdersWhenShutdown {
			s.logger.Infof("keepOrdersWhenShutdown is set, will keep the orders on the exchange")
			return
		}

		if err := s.CloseGrid(ctx); err != nil {
			s.logger.WithError(err).Errorf("grid graceful order cancel error")
		}
	})

	if !s.TriggerPrice.IsZero() {
		session.MarketDataStream.OnKLineClosed(s.newTriggerPriceHandler(ctx, session))
	}

	if !s.StopLossPrice.IsZero() {
		session.MarketDataStream.OnKLineClosed(s.newStopLossPriceHandler(ctx, session))
	}

	if !s.TakeProfitPrice.IsZero() {
		session.MarketDataStream.OnKLineClosed(s.newTakeProfitHandler(ctx, session))
	}

	if !s.TakeProfitRatio.IsZero() {
		session.MarketDataStream.OnKLineClosed(s.newTakeProfitRatioHandler(ctx, session))
	}

	// detect if there are previous grid orders on the order book
	session.UserDataStream.OnStart(func() {
		if s.ClearOpenOrdersWhenStart {
			s.logger.Infof("clearOpenOrdersWhenStart is set, clearing open orders...")
			if err := s.clearOpenOrders(ctx, session); err != nil {
				s.logger.WithError(err).Errorf("clearOpenOrdersWhenStart error")
			}
		}

		if s.ClearOpenOrdersIfMismatch {
			s.logger.Infof("clearOpenOrdersIfMismatch is set, checking mismatched orders...")
			mismatch, err := s.openOrdersMismatches(ctx, session)
			if err != nil {
				s.logger.WithError(err).Errorf("clearOpenOrdersIfMismatch error")
			} else if mismatch {
				if err2 := s.clearOpenOrders(ctx, session); err2 != nil {
					s.logger.WithError(err2).Errorf("clearOpenOrders error")
				}
			}
		}

		if s.ClearDuplicatedPriceOpenOrders {
			s.logger.Infof("clearDuplicatedPriceOpenOrders is set, finding duplicated open orders...")
			if err := s.cancelDuplicatedPriceOpenOrders(ctx, session); err != nil {
				s.logger.WithError(err).Errorf("cancelDuplicatedPriceOpenOrders error")
			}
		}
	})

	// if TriggerPrice is zero, that means we need to open the grid when start up
	if s.TriggerPrice.IsZero() {
		session.UserDataStream.OnAuth(func() {
			s.logger.Infof("user data stream authenticated, start the process")
			if !bbgo.IsBackTesting {
				time.AfterFunc(3*time.Second, func() {
					if err := s.startProcess(ctx, session); err != nil {
						return
					}

					s.recoverPeriodically(ctx)
				})
			} else {
				s.startProcess(ctx, session)
			}
		})
	}

	return nil
}

func (s *Strategy) startProcess(ctx context.Context, session *bbgo.ExchangeSession) error {
	if s.RecoverOrdersWhenStart {
		// do recover only when triggerPrice is not set and not in the back-test mode
		s.logger.Infof("recoverWhenStart is set, trying to recover grid orders...")
		if err := s.recover(ctx); err != nil {
			// if recover fail, return and do not open grid
			s.logger.WithError(err).Error("failed to start process, recover error")
			s.EmitGridError(errors.Wrapf(err, "failed to start process, recover error"))
			return err
		}

		s.EmitGridReady()
	}

	// avoid using goroutine here for back-test
	if err := s.openGrid(ctx, session); err != nil {
		s.EmitGridError(errors.Wrapf(err, "failed to start process, setup grid orders error"))
		return err
	}

	return nil
}

// openOrdersMismatches verifies if the open orders are on the grid pins
// return true if mismatches
func (s *Strategy) openOrdersMismatches(ctx context.Context, session *bbgo.ExchangeSession) (bool, error) {
	openOrders, err := session.Exchange.QueryOpenOrders(ctx, s.Symbol)
	if err != nil {
		return false, err
	}

	if len(openOrders) == 0 {
		return false, nil
	}

	grid := s.newGrid()
	for _, o := range openOrders {
		// Manual TP/SL/algo orders are not grid pins; ignore them for mismatch.
		if !isGridPinOpenOrder(o) {
			continue
		}
		// if any of the open order is not on the grid, or out of the range
		// we should cancel all of them
		if !grid.HasPrice(o.Price) || grid.OutOfRange(o.Price) {
			return true, nil
		}
	}

	return false, nil
}

func (s *Strategy) cancelDuplicatedPriceOpenOrders(ctx context.Context, session *bbgo.ExchangeSession) error {
	s.lockWriteOrders()
	defer s.unlockWriteOrders()

	openOrders, err := retry.QueryOpenOrdersUntilSuccessful(ctx, session.Exchange, s.Symbol)
	if err != nil {
		return err
	}

	// Only consider this strategy's grid pin LIMIT orders. Manual TP/SL/algo or
	// foreign-group LIMIT must not be treated as grid duplicates (87c5a56dd).
	gridOrders := s.filterStrategyGridPinOpenOrders(openOrders)
	if skipped := len(openOrders) - len(gridOrders); skipped > 0 {
		s.logger.Infof(
			"%s: cancelDuplicatedPriceOpenOrders: scanning %d grid pin(s), ignoring %d non-grid order(s)",
			s.Symbol, len(gridOrders), skipped,
		)
	}
	if len(gridOrders) == 0 {
		return nil
	}

	dupOrders := s.findDuplicatedPriceOpenOrders(gridOrders)

	if len(dupOrders) > 0 {
		s.debugOrders("DUPLICATED ORDERS", dupOrders)
		return session.Exchange.CancelOrders(ctx, dupOrders...)
	}

	s.logger.Infof("no duplicated order found")
	return nil
}

func (s *Strategy) findDuplicatedPriceOpenOrders(openOrders []types.Order) (dupOrders []types.Order) {
	orderBook := bbgo.NewActiveOrderBook(s.Symbol)
	for _, openOrder := range openOrders {
		existingOrder := orderBook.Lookup(func(o types.Order) bool {
			// Same pin price can hold buy and sell across twin levels; duplicates
			// are same price AND same side.
			return o.Price.Compare(openOrder.Price) == 0 && o.Side == openOrder.Side
		})

		if existingOrder != nil {
			// found duplicated order
			// compare creation time and remove the latest created order
			// if the creation time equals, then we can just cancel one of them
			s.debugOrders(
				fmt.Sprintf("found duplicated order at price %s %s, comparing orders", openOrder.Side, openOrder.Price.String()),
				[]types.Order{*existingOrder, openOrder})

			dupOrder := *existingOrder
			if openOrder.CreationTime.After(existingOrder.CreationTime.Time()) {
				dupOrder = openOrder
			} else if openOrder.CreationTime.Before(existingOrder.CreationTime.Time()) {
				// override the existing order and take the existing order as a duplicated one
				orderBook.Add(openOrder)
			}

			dupOrders = append(dupOrders, dupOrder)
		} else {
			orderBook.Add(openOrder)
		}
	}

	return dupOrders
}

func (s *Strategy) newClientOrderID() string {
	if s.session != nil && s.session.ExchangeName == types.ExchangeMax {
		return uuid.New().String()
	}
	return ""
}

func (s *Strategy) lockWriteOrders() {
	if bbgo.IsBackTesting {
		return
	}
	s.writeMutex.Lock()
}

func (s *Strategy) unlockWriteOrders() {
	if bbgo.IsBackTesting {
		return
	}
	s.writeMutex.Unlock()
}

// autoRangeFromPivots returns the last pivot high and the last pivot low of the kline history as the grid price range.
// It returns zero for a side that has no pivot found.
//
// The legacy pivot indicators did not keep the non-positive pivots, so they are skipped here as well.
func autoRangeFromPivots(indicators *bbgo.IndicatorSet, iw types.IntervalWindow) (upperPrice, lowerPrice fixedpoint.Value) {
	pivotHigh := indicators.PivotHigh(iw)
	pivotLow := indicators.PivotLow(iw)
	return fixedpoint.NewFromFloat(lastPositive(pivotHigh.Float64Series)),
		fixedpoint.NewFromFloat(lastPositive(pivotLow.Float64Series))
}

// lastPositive returns the latest positive value of the series, or zero if there is none
func lastPositive(series *types.Float64Series) float64 {
	for i := 0; i < series.Length(); i++ {
		if v := series.Last(i); v > 0.0 {
			return v
		}
	}

	return 0.0
}
