BINARY  := clustoscope
VERSION ?= 0.1.0
LDFLAGS := -s -w -X main.version=$(VERSION)

APP     := dist/Clustoscope K3s.app
INSTALL_DIR ?= /Applications

.PHONY: run demo build app install dmg test dist clean

run:
	go run .

demo:
	go run . -demo

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(BINARY) .

# Mac app: Swift window + the Go server, signed for this machine.
app:
	rm -rf "$(APP)"
	mkdir -p "$(APP)/Contents/MacOS" "$(APP)/Contents/Resources" build
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o "$(APP)/Contents/Resources/clustoscope-server" .
	swiftc -O -target $$(uname -m)-apple-macos13.0 macapp/main.swift -o "$(APP)/Contents/MacOS/Clustoscope"
	swiftc macapp/icon.swift -o build/icon && ./build/icon build/AppIcon.iconset
	iconutil -c icns build/AppIcon.iconset -o "$(APP)/Contents/Resources/AppIcon.icns"
	sed 's/__VERSION__/$(VERSION)/' macapp/Info.plist > "$(APP)/Contents/Info.plist"
	codesign --force --sign - "$(APP)/Contents/Resources/clustoscope-server"
	codesign --force --sign - "$(APP)"
	@echo "Built $(APP)"

install: app
	rm -rf "$(INSTALL_DIR)/Clustoscope K3s.app"
	cp -R "$(APP)" "$(INSTALL_DIR)/"
	@echo "Installed $(INSTALL_DIR)/Clustoscope K3s.app"

dmg: app
	rm -rf build/dmg && mkdir -p build/dmg
	cp -R "$(APP)" build/dmg/ && ln -s /Applications build/dmg/Applications
	hdiutil create -volname "Clustoscope K3s" -srcfolder build/dmg -ov -format UDZO dist/Clustoscope-K3s-$(VERSION).dmg

test:
	go vet ./... && go test -race ./...

dist:
	GOOS=darwin  GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-darwin-arm64 .
	GOOS=darwin  GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-darwin-amd64 .
	GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-amd64 .
	GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-windows-amd64.exe .

clean:
	rm -rf bin build dist
