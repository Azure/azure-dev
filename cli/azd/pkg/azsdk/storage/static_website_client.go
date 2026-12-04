// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/service"
)

// StaticWebsiteContainerName is the blob container Azure Storage serves static website content from.
const StaticWebsiteContainerName = "$web"

// StaticWebsiteProperties describes the static website configuration of a storage account blob service.
type StaticWebsiteProperties struct {
	Enabled              bool
	IndexDocument        string
	ErrorDocument404Path string
}

// StaticWebsiteClient manages static website hosting and content for a storage account blob service.
type StaticWebsiteClient struct {
	client *azblob.Client
}

// NewStaticWebsiteClient creates a StaticWebsiteClient for the blob service endpoint of a storage account,
// for example "https://myaccount.blob.core.windows.net/".
func NewStaticWebsiteClient(
	blobEndpoint string,
	credential azcore.TokenCredential,
	clientOptions *azcore.ClientOptions,
) (*StaticWebsiteClient, error) {
	options := &azblob.ClientOptions{}
	if clientOptions != nil {
		options.ClientOptions = *clientOptions
	}

	client, err := azblob.NewClient(blobEndpoint, credential, options)
	if err != nil {
		return nil, fmt.Errorf("creating blob client: %w", err)
	}

	return &StaticWebsiteClient{client: client}, nil
}

// GetStaticWebsite returns the static website configuration of the blob service.
func (c *StaticWebsiteClient) GetStaticWebsite(ctx context.Context) (*StaticWebsiteProperties, error) {
	resp, err := c.client.ServiceClient().GetProperties(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("getting blob service properties: %w", err)
	}

	props := &StaticWebsiteProperties{}
	if sw := resp.StaticWebsite; sw != nil {
		props.Enabled = sw.Enabled != nil && *sw.Enabled
		if sw.IndexDocument != nil {
			props.IndexDocument = *sw.IndexDocument
		}
		if sw.ErrorDocument404Path != nil {
			props.ErrorDocument404Path = *sw.ErrorDocument404Path
		}
	}

	return props, nil
}

// EnableStaticWebsite turns on static website hosting. Other blob service properties are left unchanged.
// errorDocument404Path is optional.
func (c *StaticWebsiteClient) EnableStaticWebsite(
	ctx context.Context,
	indexDocument string,
	errorDocument404Path string,
) error {
	staticWebsite := &service.StaticWebsite{
		Enabled:       new(true),
		IndexDocument: new(indexDocument),
	}
	if errorDocument404Path != "" {
		staticWebsite.ErrorDocument404Path = new(errorDocument404Path)
	}

	_, err := c.client.ServiceClient().SetProperties(ctx, &service.SetPropertiesOptions{
		StaticWebsite: staticWebsite,
	})
	if err != nil {
		return fmt.Errorf("enabling static website: %w", err)
	}

	return nil
}

// EnsureWebContainer creates the $web container when it does not exist. Azure Storage creates it when static
// website hosting is enabled, but it can be deleted independently afterwards.
func (c *StaticWebsiteClient) EnsureWebContainer(ctx context.Context) error {
	_, err := c.client.CreateContainer(ctx, StaticWebsiteContainerName, nil)
	if err != nil && !bloberror.HasCode(err, bloberror.ContainerAlreadyExists) {
		return fmt.Errorf("creating container '%s': %w", StaticWebsiteContainerName, err)
	}

	return nil
}

// BlobListing holds the entries of the $web container.
type BlobListing struct {
	// Files are the content blobs.
	Files []string
	// Directories are the directory entries of accounts with a hierarchical namespace. Flat accounts have none.
	Directories []string
}

// ListBlobs lists the entries of the $web container, separating the directory entries of accounts with a hierarchical
// namespace from content blobs: directories are not content, and Azure rejects deleting non-empty directories.
func (c *StaticWebsiteClient) ListBlobs(ctx context.Context) (*BlobListing, error) {
	listing := &BlobListing{Files: []string{}, Directories: []string{}}
	pager := c.client.NewListBlobsFlatPager(StaticWebsiteContainerName, &azblob.ListBlobsFlatOptions{
		Include: container.ListBlobsInclude{Metadata: true},
	})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing blobs in '%s': %w", StaticWebsiteContainerName, err)
		}

		for _, item := range page.Segment.BlobItems {
			switch {
			case item.Name == nil:
			case isDirectoryBlob(item.Metadata):
				listing.Directories = append(listing.Directories, *item.Name)
			default:
				listing.Files = append(listing.Files, *item.Name)
			}
		}
	}

	return listing, nil
}

// isDirectoryBlob reports whether blob metadata marks a hierarchical namespace directory (hdi_isfolder=true).
func isDirectoryBlob(metadata map[string]*string) bool {
	for key, value := range metadata {
		if strings.EqualFold(key, "hdi_isfolder") && value != nil && strings.EqualFold(*value, "true") {
			return true
		}
	}

	return false
}

// UploadFile uploads a local file into the $web container with the given content type.
func (c *StaticWebsiteClient) UploadFile(
	ctx context.Context,
	blobName string,
	filePath string,
	contentType string,
) error {
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("opening '%s': %w", filePath, err)
	}
	defer file.Close()

	_, err = c.client.UploadFile(ctx, StaticWebsiteContainerName, blobName, file, &azblob.UploadFileOptions{
		HTTPHeaders: &blob.HTTPHeaders{
			BlobContentType: new(contentType),
		},
	})
	if err != nil {
		return fmt.Errorf("uploading '%s': %w", blobName, err)
	}

	return nil
}

// DeleteBlob deletes a blob and its snapshots from the $web container, which azd fully owns. Deleting a blob that no
// longer exists is not an error.
func (c *StaticWebsiteClient) DeleteBlob(ctx context.Context, blobName string) error {
	_, err := c.client.DeleteBlob(ctx, StaticWebsiteContainerName, blobName, &blob.DeleteOptions{
		DeleteSnapshots: new(blob.DeleteSnapshotsOptionTypeInclude),
	})
	if err != nil && !bloberror.HasCode(err, bloberror.BlobNotFound) {
		return fmt.Errorf("deleting '%s': %w", blobName, err)
	}

	return nil
}

// DeleteDirectory deletes an empty directory entry of an account with a hierarchical namespace from the $web
// container. Deleting a directory that no longer exists is not an error.
func (c *StaticWebsiteClient) DeleteDirectory(ctx context.Context, directoryName string) error {
	_, err := c.client.DeleteBlob(ctx, StaticWebsiteContainerName, directoryName, nil)
	if err != nil && !bloberror.HasCode(err, bloberror.BlobNotFound) {
		return fmt.Errorf("deleting directory '%s': %w", directoryName, err)
	}

	return nil
}

// IsAuthorizationError reports whether err is a blob data-plane authorization failure, which typically means
// the caller is missing a data role such as Storage Blob Data Contributor or is blocked by network rules.
func IsAuthorizationError(err error) bool {
	if bloberror.HasCode(err,
		bloberror.AuthorizationPermissionMismatch,
		bloberror.AuthorizationFailure,
		bloberror.InsufficientAccountPermissions,
	) {
		return true
	}

	if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok {
		return respErr.StatusCode == 403
	}

	return false
}
