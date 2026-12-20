package engine

// earliestExpired walks a heap without removing leases.  each pending
// index names the earliest lease in its subtree.  visiting the earliest
// root first keeps new arrivals from delaying older expired leases.
func earliestExpired(dst []int, n, limit int, less func(int, int) bool, expired func(int) bool) []int {
	var buf [257]int
	pending := buf[:1]
	for len(pending) > 0 {
		idx := pending[0]
		dst = append(dst, idx)
		if len(dst) == limit {
			break
		}

		last := len(pending) - 1
		pending[0] = pending[last]
		pending = pending[:last]
		for parent := 0; 2*parent+1 < last; {
			child := 2*parent + 1
			if child+1 < last && less(pending[child+1], pending[child]) {
				child++
			}
			if !less(pending[child], pending[parent]) {
				break
			}
			pending[child], pending[parent] = pending[parent], pending[child]
			parent = child
		}
		for child := 2*idx + 1; child <= 2*idx+2 && child < n; child++ {
			if !expired(child) {
				continue
			}
			pos := len(pending)
			pending = append(pending, child)
			for pos > 0 {
				parent := (pos - 1) / 2
				if !less(child, pending[parent]) {
					break
				}
				pending[pos] = pending[parent]
				pos = parent
			}
			pending[pos] = child
		}
	}
	return dst
}
