package main

import (
	"os"
	"testing"

	"github.com/BryanSant/syre/internal/testenv"
)

func TestMain(m *testing.M) { os.Exit(testenv.Main(m)) }
