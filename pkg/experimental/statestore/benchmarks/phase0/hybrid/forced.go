package main

import (
	"bufio"
	"fmt"
	"os"
	"time"
)

func export(path string, n, count int) {
	start := time.Now()
	g := make(filter, (n*10+63)/64)
	for i := range n {
		g.probe(item(i), true)
	}
	f, err := os.Create(path + ".tmp")
	check(err)
	w := bufio.NewWriter(f)
	for i := n; count > 0; i++ {
		k := item(i)
		if !g.probe(k, false) {
			continue
		}
		_, err = w.Write(k[:])
		check(err)
		count--
	}
	check(w.Flush())
	check(f.Close())
	check(os.Rename(path+".tmp", path))
	fmt.Printf("exported=%s elapsed=%v\n", path, time.Since(start))
}
