.PHONY: build test proto dist clean

build:
	go build -o quickshare ./cmd/quickshare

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
	GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/quickshare-linux-amd64 ./cmd/quickshare
	GOOS=linux   GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/quickshare-linux-arm64 ./cmd/quickshare
	GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/quickshare-windows-amd64.exe ./cmd/quickshare

clean:
	rm -rf quickshare quickshare.exe dist
