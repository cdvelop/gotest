package main

import (
	"os"

	"github.com/cdvelop/gotest"
)

func main() {
	gotest.Run(os.Args[1:]...)
}
