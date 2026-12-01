.PHONY: clean test test-integration run-versitygw run-local install dist

# Local S3-compatible server (versitygw) used for verification.
# Each directory under VGW_DIR is a bucket.
# versitygw needs an absolute path.
VGW_DIR ?= $(CURDIR)/tmp/versitygw
VGW_ADDR ?= 127.0.0.1:7070
VGW_ACCESS_KEY ?= sssftp
VGW_SECRET_KEY ?= sssftp-secret
SSSFTP_ADDR ?= 127.0.0.1:2222

sssftp: go.* *.go cmd/sssftp/*.go
	go build -o $@ ./cmd/sssftp

clean:
	rm -rf sssftp dist/ tmp/

test:
	go test -race ./...

# Start versitygw, run all tests including the integration tests, stop versitygw.
test-integration:
	@mkdir -p $(VGW_DIR)
	@versitygw --port $(VGW_ADDR) --access $(VGW_ACCESS_KEY) --secret $(VGW_SECRET_KEY) --quiet posix $(VGW_DIR) & \
	pid=$$!; trap "kill $$pid" EXIT; \
	for i in $$(seq 50); do curl -s -o /dev/null http://$(VGW_ADDR) && break; sleep 0.1; done; \
	SSSFTP_TEST_S3_ENDPOINT=http://$(VGW_ADDR) \
	SSSFTP_TEST_S3_ACCESS_KEY=$(VGW_ACCESS_KEY) \
	SSSFTP_TEST_S3_SECRET_KEY=$(VGW_SECRET_KEY) \
	go test -race -count=1 ./...

# Run versitygw in the foreground with a bucket named "test".
run-versitygw:
	mkdir -p $(VGW_DIR)/test
	versitygw --port $(VGW_ADDR) --access $(VGW_ACCESS_KEY) --secret $(VGW_SECRET_KEY) posix $(VGW_DIR)

# Run sssftp in front of the versitygw started by run-versitygw.
# Log in with: sftp -P 2222 $(VGW_ACCESS_KEY)@127.0.0.1  (password: $(VGW_SECRET_KEY))
run-local:
	mkdir -p tmp
	go run ./cmd/sssftp -listen $(SSSFTP_ADDR) -host-key tmp/host_key -endpoint http://$(VGW_ADDR)

install:
	go install github.com/fujiwara/sssftp/cmd/sssftp

dist:
	goreleaser build --snapshot --clean
