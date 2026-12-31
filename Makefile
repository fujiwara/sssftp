.PHONY: clean test spec fuzz test-integration test-integration-s3rp run-versitygw run-local install dist

# Local S3-compatible server (versitygw) used for verification.
# Each directory under VGW_DIR is a bucket.
# versitygw needs an absolute path.
VGW_DIR ?= $(CURDIR)/tmp/versitygw
VGW_ADDR ?= 127.0.0.1:7070
VGW_ACCESS_KEY ?= sssftp
VGW_SECRET_KEY ?= sssftp-secret
SSSFTP_ADDR ?= 127.0.0.1:2222

# fujiwara/s3rp with its in-process object store (s3tests-harness, pinned in
# mise.toml), the second backend of the integration tests. Its keys are
# fixed: one of the tenant "main", and one of another tenant.
S3RP_ADDR ?= 127.0.0.1:7481
S3RP_ACCESS_KEY = S3RPMAINKEY000000000
S3RP_SECRET_KEY = s3rpmainsecret0000000000000000000000000k
S3RP_OTHER_ACCESS_KEY = S3RPALTKEY0000000000
S3RP_OTHER_SECRET_KEY = s3rpaltsecret00000000000000000000000000k

sssftp: go.* *.go cmd/sssftp/*.go
	go build -o $@ ./cmd/sssftp

clean:
	rm -rf sssftp dist/ tmp/

# -count=1: a result from the cache would not run the scenarios that are
# made at random anew.
test:
	go test -race -count=1 ./...

# Every state of the specs under spec/, with goint (the version of go.mod):
# their invariants and temporal properties hold, and each mutant in them
# breaks what it names.
spec:
	go tool goint check ./...

# Each fuzz test for FUZZTIME, making new inputs. A failing input is kept
# under testdata/fuzz and then runs with the other tests.
FUZZTIME ?= 30s
fuzz:
	@list=$$(go test -list '^Fuzz' .) || { echo "$$list"; exit 1; }; \
	names=$$(echo "$$list" | grep '^Fuzz'); \
	[ -n "$$names" ] || { echo "no fuzz tests found"; exit 1; }; \
	for f in $$names; do \
		echo "== $$f"; \
		go test -run '^$$' -fuzz "^$$f\$$" -fuzztime $(FUZZTIME) . || exit 1; \
	done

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

# The same against s3rp, which also has tenants (TestTenantIsolation).
test-integration-s3rp:
	@mkdir -p tmp
	@s3tests-harness -listen $(S3RP_ADDR) -backend-endpoint memory 2> tmp/s3rp.log & \
	pid=$$!; trap "kill $$pid" EXIT; \
	for i in $$(seq 50); do curl -s -o /dev/null http://$(S3RP_ADDR) && break; sleep 0.1; done; \
	SSSFTP_TEST_S3_ENDPOINT=http://$(S3RP_ADDR) \
	SSSFTP_TEST_S3_ACCESS_KEY=$(S3RP_ACCESS_KEY) \
	SSSFTP_TEST_S3_SECRET_KEY=$(S3RP_SECRET_KEY) \
	SSSFTP_TEST_S3_OTHER_ACCESS_KEY=$(S3RP_OTHER_ACCESS_KEY) \
	SSSFTP_TEST_S3_OTHER_SECRET_KEY=$(S3RP_OTHER_SECRET_KEY) \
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
