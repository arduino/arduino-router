// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"

	"github.com/arduino/arduino-router/msgpackrpc"

	"github.com/arduino/go-paths-helper"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Printf("Usage: %s <METHOD> [<ARG> [<ARG> ...]]\n", os.Args[0])
		os.Exit(1)
	}

	c, err := net.Dial("unix", paths.TempDir().Join("arduino-router.sock").String())
	if err != nil {
		fmt.Println("Error connecting to server:", err)
		os.Exit(1)
	}

	conn := msgpackrpc.NewConnection(c, c, nil, nil, nil)
	defer conn.Close()
	go func() { _ = conn.Run() }()

	// Client
	method := os.Args[1]
	args := []any{}
	for _, arg := range os.Args[2:] {
		if arg == "true" {
			args = append(args, true)
		} else if arg == "false" {
			args = append(args, false)
		} else if arg == "nil" {
			args = append(args, nil)
		} else if i, err := strconv.Atoi(arg); err == nil {
			args = append(args, i)
		} else {
			args = append(args, arg)
		}
	}
	reqResult, reqError, err := conn.SendRequest(context.Background(), method, args...)
	switch {
	case err != nil:
		fmt.Println("Error sending request:", err)
	case reqError != nil:
		fmt.Println("Error in response:", reqError)
	default:
		fmt.Println("Response:", reqResult)
	}
}
