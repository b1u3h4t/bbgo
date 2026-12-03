package batch

import (
	"context"
	"time"

	"golang.org/x/time/rate"

	"github.com/c9s/bbgo/pkg/exchange/retry"
	"github.com/c9s/bbgo/pkg/types"
)

var closedErrChan = make(chan error)

// defaultTradeBatchLimiter spaces TradeBatchQuery pages so startup/history sync
// does not stampede the exchange when many symbols catch up back-to-back.
var defaultTradeBatchLimiter = rate.NewLimiter(rate.Every(350*time.Millisecond), 1)

func init() {
	close(closedErrChan)
}

type TradeBatchQuery struct {
	types.ExchangeTradeHistoryService

	DisableBackoff bool

	// Limiter overrides the default page pacing; nil uses defaultTradeBatchLimiter.
	Limiter *rate.Limiter
}

func (e TradeBatchQuery) Query(
	ctx context.Context, symbol string, options *types.TradeQueryOptions, opts ...Option,
) (c chan types.Trade, errC chan error) {
	if options.EndTime == nil {
		now := time.Now()
		options.EndTime = &now
	}

	limiter := e.Limiter
	if limiter == nil {
		limiter = defaultTradeBatchLimiter
	}

	query := &AsyncTimeRangedBatchQuery{
		Type:    types.Trade{},
		Limiter: limiter,
		Q: func(startTime, endTime time.Time) (interface{}, error) {
			return retry.QueryTradesUntilSuccessfulLite(
				ctx,
				e.ExchangeTradeHistoryService,
				symbol,
				&types.TradeQueryOptions{
					StartTime:   &startTime,
					EndTime:     &endTime,
					Limit:       options.Limit,
					LastTradeID: options.LastTradeID,
				})
		},
		T: func(obj interface{}) time.Time {
			return time.Time(obj.(types.Trade).Time)
		},
		ID: func(obj interface{}) string {
			trade := obj.(types.Trade)
			if trade.ID > options.LastTradeID {
				options.LastTradeID = trade.ID
			}

			return trade.Key().String()
		},
		JumpIfEmpty:    24*time.Hour - 5*time.Minute, // exchange may not have trades in the last 24 hours
		DisableBackoff: e.DisableBackoff,
	}

	for _, opt := range opts {
		opt(query)
	}

	c = make(chan types.Trade, 100)
	errC = query.Query(ctx, c, *options.StartTime, *options.EndTime)
	return c, errC
}
