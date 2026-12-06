package tax

import (
	"context"
	"sync"
)

// FakeProvider is a TaxProvider for tests. By default it delegates to the
// manual provider (so results are realistic); set Err to make every call fail,
// or Result to return a canned answer. It records every request it sees.
//
// It lives in the main package (not a _test file) so handler tests in other
// packages can use it.
type FakeProvider struct {
	ProviderName string     // defaults to "manual"
	Err          error      // returned from Calculate when non-nil
	Result       *TaxResult // returned verbatim when non-nil

	mu       sync.Mutex
	Requests []TaxRequest
}

// Name implements TaxProvider.
func (f *FakeProvider) Name() string {
	if f.ProviderName == "" {
		return ProviderManual
	}
	return f.ProviderName
}

// Calculate implements TaxProvider.
func (f *FakeProvider) Calculate(ctx context.Context, req TaxRequest) (TaxResult, error) {
	f.mu.Lock()
	f.Requests = append(f.Requests, req)
	f.mu.Unlock()

	if f.Err != nil {
		return TaxResult{}, f.Err
	}
	if f.Result != nil {
		return *f.Result, nil
	}
	res, err := NewManualRateProvider().Calculate(ctx, req)
	res.Provider = f.Name()
	return res, err
}
