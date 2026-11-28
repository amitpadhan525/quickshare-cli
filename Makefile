VERSION ?= 0.2.0-beta.7
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test proto dist deb appimage clean

build:
	go build -trimpath -ldflags="$(LDFLAGS)" -o quickshare ./cmd/quickshare

test:
	go test -race -v ./...

proto:
	protoc -I=proto \
	  --go_out=. --go_opt=module=github.com/amitpadhan525/quickshare-cli \
	  --go_opt=Msecuremessage.proto=github.com/amitpadhan525/quickshare-cli/internal/pb/securemessage \
	  --go_opt=Msecuregcm.proto=github.com/amitpadhan525/quickshare-cli/internal/pb/securegcm \
	  --go_opt=Mukey.proto=github.com/amitpadhan525/quickshare-cli/internal/pb/securegcm \
	  --go_opt=Mdevice_to_device_messages.proto=github.com/amitpadhan525/quickshare-cli/internal/pb/securegcm \
	  --go_opt=Moffline_wire_formats.proto=github.com/amitpadhan525/quickshare-cli/internal/pb/connections \
	  --go_opt=Msharing_enums.proto=github.com/amitpadhan525/quickshare-cli/internal/pb/sharing_enums \
	  --go_opt=Mwire_format.proto=github.com/amitpadhan525/quickshare-cli/internal/pb/sharing \
	  proto/*.proto

dist:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/quickshare-linux-amd64 ./cmd/quickshare
	CGO_ENABLED=0 GOOS=linux   GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/quickshare-linux-arm64 ./cmd/quickshare
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/quickshare-windows-amd64.exe ./cmd/quickshare

deb: dist
	bash packaging/deb/build-deb.sh "$(VERSION)" amd64 dist/quickshare-linux-amd64 "dist/quickshare-cli_$(VERSION)_amd64.deb"
	bash packaging/deb/build-deb.sh "$(VERSION)" arm64 dist/quickshare-linux-arm64 "dist/quickshare-cli_$(VERSION)_arm64.deb"

appimage: dist
	bash packaging/appimage/build-appimage.sh "$(VERSION)" x86_64 dist/quickshare-linux-amd64 "dist/quickshare-cli-$(VERSION)-x86_64.AppImage"

clean:
	rm -rf quickshare quickshare.exe dist
