package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/basetenlabs/baseten-go/client"
	"github.com/klauspost/compress/zstd"
	"github.com/zeebo/blake3"
)

// volumePushFunc publishes a directory as a new volume version. It is a seam so
// unit tests can observe when the resource pushes and with what, without the
// volume service's upload protocol.
type volumePushFunc func(ctx context.Context, opts client.PushVolumeOptions) (*client.PushVolumeResult, error)

// volumeDefaultPush returns the push the provider runs for real, supplying the
// hasher and object store baseten-go leaves to the caller.
func volumeDefaultPush(managementClient *client.ManagementClient) volumePushFunc {
	return func(ctx context.Context, opts client.PushVolumeOptions) (*client.PushVolumeResult, error) {
		opts.Hasher = volumeHasher
		// Lets the push read the previous version, so unchanged content is not
		// uploaded again.
		opts.Store = &volumeObjectStore{}
		return managementClient.PushVolume(ctx, opts)
	}
}

// volumeHasher is the hash volume content addressing is defined in terms of: an
// unkeyed BLAKE3 with a 32-byte digest.
func volumeHasher() hash.Hash {
	return blake3.New()
}

// volumeHashedModeBits are the mode bits a push records: permissions plus
// setuid, setgid, and sticky.
const volumeHashedModeBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// volumeDirHash identifies a directory's contents the way a push would record
// them: every entry's relative path and kind, a file's bytes and mode bits, a
// directory's mode bits, and a symlink's target. Symlinks are not followed,
// matching the push.
func volumeDirHash(dir string) (string, error) {
	// WalkDir does not descend into a root that is itself a symlink.
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}

	hasher := sha256.New()
	// WalkDir visits in lexical order, so the same tree always produces the same
	// sequence. Every field is length-delimited so no combination of path and
	// content can be rearranged into the same digest.
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)

		var kind, detail string
		switch {
		case entry.Type()&fs.ModeSymlink != 0:
			kind = "link"
			if detail, err = os.Readlink(path); err != nil {
				return err
			}
		case entry.IsDir():
			info, err := entry.Info()
			if err != nil {
				return err
			}
			kind, detail = "dir", fmt.Sprintf("%o", info.Mode()&volumeHashedModeBits)
		case entry.Type().IsRegular():
			info, err := entry.Info()
			if err != nil {
				return err
			}
			content, err := volumeFileHash(path)
			if err != nil {
				return err
			}
			kind, detail = "file", fmt.Sprintf("%o:%s", info.Mode()&volumeHashedModeBits, content)
		default:
			return fmt.Errorf("%s is neither a file, a directory, nor a symlink, so it cannot be pushed", rel)
		}
		fmt.Fprintf(hasher, "%d:%s%d:%s%d:%s", len(rel), rel, len(kind), kind, len(detail), detail)
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func volumeFileHash(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// volumeObjectStore reads a volume's stored objects, which is how a push reads
// the version it deduplicates against. The volume service leases credentials
// per request, so the S3 client is rebuilt whenever they change and cached in
// between.
type volumeObjectStore struct {
	mu     sync.Mutex
	key    string
	client *s3.Client
}

func (s *volumeObjectStore) DownloadObject(
	ctx context.Context, req client.VolumeObjectDownload,
) (*client.VolumeObjectResult, error) {
	out, err := s.clientFor(req).GetObject(ctx, &s3.GetObjectInput{
		Bucket: &req.Bucket,
		Key:    &req.Key,
	})
	if err != nil {
		return nil, fmt.Errorf("reading object %s: %w", req.Key, err)
	}
	return &client.VolumeObjectResult{
		Body:        out.Body,
		ContentType: aws.ToString(out.ContentType),
		Size:        aws.ToInt64(out.ContentLength),
	}, nil
}

func (s *volumeObjectStore) Decompressor(r io.Reader) (io.ReadCloser, error) {
	decoder, err := zstd.NewReader(r)
	if err != nil {
		return nil, err
	}
	return decoder.IOReadCloser(), nil
}

func (s *volumeObjectStore) clientFor(req client.VolumeObjectDownload) *s3.Client {
	// Keyed on what the client is built from. The bucket rides on each request.
	key := strings.Join([]string{
		req.Endpoint, req.Region, req.Credentials.AccessKeyID, req.Credentials.SessionToken,
	}, "\x00")

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil && s.key == key {
		return s.client
	}
	cfg := aws.Config{
		Region: req.Region,
		Credentials: awscreds.NewStaticCredentialsProvider(
			req.Credentials.AccessKeyID, req.Credentials.SecretAccessKey, req.Credentials.SessionToken),
	}
	// Empty for AWS itself, where the SDK resolves the endpoint from the region.
	if req.Endpoint != "" {
		cfg.BaseEndpoint = &req.Endpoint
	}
	s.key, s.client = key, s3.NewFromConfig(cfg)
	return s.client
}
