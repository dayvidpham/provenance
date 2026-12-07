//go:build provenance_testhooks

package provenance

type fusedFenceHook struct {
	beforeFenceTransaction func(string)
}

// SetFusedFenceObserverForTest pauses this allocator before a DBOS transaction.
func (a *FusedGovernedAllocator) SetFusedFenceObserverForTest(observer func(string)) {
	a.beforeFenceTransaction = observer
}

func (a *FusedGovernedAllocator) beforeFusedFenceTransaction(path string) {
	if a.beforeFenceTransaction != nil {
		a.beforeFenceTransaction(path)
	}
}
