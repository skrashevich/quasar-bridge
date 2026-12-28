//go:build !linux

package main

import "net/http"

func chatGPTHTTPClient() *http.Client { return nil }
