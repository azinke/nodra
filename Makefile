GO ?= go
ASCIIDOCTOR ?= asciidoctor
STATICCHECK := honnef.co/go/tools/cmd/staticcheck@v0.8.2

.PHONY: build test lint docs manpages
.DELETE_ON_ERROR:

REFERENCE_DIR := docs/reference
SIDEBAR := $(REFERENCE_DIR)/docinfo-header.html
DOCS_DIR := build/docs
MAN_DIR := build/man
REFERENCE_NAMES := $(basename $(notdir $(wildcard $(REFERENCE_DIR)/nodra-*.adoc)))
REFERENCE_PARTIALS := $(wildcard $(REFERENCE_DIR)/partials/*.adoc)
HTML_PAGES := $(addprefix $(DOCS_DIR)/,$(addsuffix .html,$(REFERENCE_NAMES)))
MAN_PAGES := $(addprefix $(MAN_DIR)/,$(REFERENCE_NAMES))

build:
	$(GO) build -o nod ./cmd/nod

test:
	$(GO) test -race -timeout 3m ./...
	cd examples/external && $(GO) test -race -timeout 3m ./...

lint:
	$(GO) vet ./...
	GOOS=windows $(GO) vet ./...
	GOOS=darwin $(GO) vet ./...
	$(GO) run $(STATICCHECK) ./...

docs: $(DOCS_DIR)/index.html $(DOCS_DIR)/manual.css $(HTML_PAGES)

manpages: $(MAN_PAGES)

$(DOCS_DIR) $(MAN_DIR):
	mkdir -p "$@"

$(DOCS_DIR)/index.html: $(REFERENCE_DIR)/index.html $(SIDEBAR) Makefile | $(DOCS_DIR)
	sed -e '/<!-- manual-sidebar -->/r $(SIDEBAR)' -e '/<!-- manual-sidebar -->/d' "$<" > "$@"

$(DOCS_DIR)/manual.css: $(REFERENCE_DIR)/manual.css | $(DOCS_DIR)
	cp "$<" "$@"

$(HTML_PAGES): $(DOCS_DIR)/%.html: $(REFERENCE_DIR)/%.adoc $(REFERENCE_PARTIALS) $(SIDEBAR) Makefile | $(DOCS_DIR)
	$(ASCIIDOCTOR) --failure-level=WARN -b html5 -d article -a role=reference-page \
		-a docinfo=shared-header -a toc -a nofooter -a webfonts! \
		-a stylesheet=manual.css -a linkcss -a copycss! -o "$@" "$<"

$(MAN_PAGES): $(MAN_DIR)/%: $(REFERENCE_DIR)/%.adoc $(REFERENCE_PARTIALS) Makefile | $(MAN_DIR)
	$(ASCIIDOCTOR) --failure-level=WARN -b manpage -o "$@" "$<"
