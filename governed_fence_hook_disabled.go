//go:build !provenance_testhooks

package provenance

type fusedFenceHook struct{}

func (a *FusedGovernedAllocator) beforeFusedFenceTransaction(string) {}
