// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build !darwin || cgo

package clusteraccess

import (
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity/cache"
)

func newPersistentTokenCache(name string) (azidentity.Cache, error) {
	return cache.New(&cache.Options{Name: name})
}
