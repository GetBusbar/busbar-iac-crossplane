package clients

import (
	"context"
	"errors"
	"io"
	"os"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"golang.org/x/sys/unix"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const maxCredentialBytes = 1 << 20

func extractCredentials(ctx context.Context, c client.Client, credentials xpv1.CredentialsSource, selectors xpv1.CommonCredentialSelectors) ([]byte, error) {
	if credentials != xpv1.CredentialsSourceFilesystem {
		return resource.CommonCredentialExtractor(ctx, credentials, c, selectors)
	}
	if selectors.Fs == nil {
		return nil, errors.New("filesystem credential path is required")
	}
	return readCredentialFile(ctx, selectors.Fs.Path)
}

func readCredentialFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateCredentialFile(os.Stat(path)); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0) //nolint:gosec // only cluster-owned configurations can select a credentials file
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close() //nolint:errcheck // read-only file
	if err := validateCredentialFile(f.Stat()); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxCredentialBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCredentialBytes {
		return nil, errors.New("credential file exceeds 1 MiB")
	}
	return data, ctx.Err()
}

func validateCredentialFile(info os.FileInfo, err error) error {
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > maxCredentialBytes {
		return errors.New("credentials must be a regular file at most 1 MiB")
	}
	return nil
}
