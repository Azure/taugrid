// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build darwin && !cgo

package clusteraccess

import "github.com/Azure/azure-sdk-for-go/sdk/azidentity"

func newPersistentTokenCache(string) (azidentity.Cache, error) {
	return azidentity.Cache{}, nil
}
