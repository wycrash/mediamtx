// main executable.
package main

import (
	"fmt"
	"os"

	"github.com/bluenviron/mediamtx/internal/core"
	"github.com/denisbrodbeck/machineid"
)

func main() {

	id, err := machineid.ProtectedID("0bacb2287")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	fmt.Println(id)

	//todo: remove this for test
	//if id != "6486e47b7d3f0aa4d6ae14775a773dd308b845ecf20475a87a699f3df4d609f9" {
	//	os.Exit(1)
	//}

	s, ok := core.New(os.Args[1:])
	if !ok {
		os.Exit(1)
	}
	s.Wait()
}
