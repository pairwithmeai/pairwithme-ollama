package sandbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"

	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/api/storage/v1"
)

var goCacheBucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]$`)

func ValidGoCacheBucket(name string) bool { return goCacheBucketName.MatchString(name) }

type GoGCSStore struct {
	svc    *storage.Service
	bucket string
}

func NewGoGCSStore(ctx context.Context, bucket, credentialsFile string) (*GoGCSStore, error) {
	if !ValidGoCacheBucket(bucket) {
		return nil, errors.New("invalid Go module cache bucket name")
	}
	var opts []option.ClientOption
	if credentialsFile != "" {
		opts = append(opts, option.WithCredentialsFile(credentialsFile))
	}
	svc, err := storage.NewService(ctx, opts...)
	if err != nil {
		return nil, errors.New("cannot initialize Go module cache credentials")
	}
	return &GoGCSStore{svc: svc, bucket: bucket}, nil
}

func (s *GoGCSStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	resp, err := s.svc.Objects.Get(s.bucket, key).Context(ctx).Download()
	if err == nil {
		return resp.Body, nil
	}
	var api *googleapi.Error
	if errors.As(err, &api) && api.Code == http.StatusNotFound {
		return nil, ErrGoBundleMiss
	}
	return nil, errors.New("cannot read Go module cache object")
}

func (s *GoGCSStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) error {
	_, err := s.svc.Objects.Insert(s.bucket, &storage.Object{Name: key, ContentType: "application/x-tar"}).IfGenerationMatch(0).
		Media(r, googleapi.ContentType("application/x-tar"), googleapi.ChunkSize(1<<20)).Context(ctx).Do()
	if err == nil {
		return nil
	}
	var api *googleapi.Error
	if errors.As(err, &api) && api.Code == http.StatusPreconditionFailed {
		return nil
	}
	return errors.New("cannot write Go module cache object")
}
