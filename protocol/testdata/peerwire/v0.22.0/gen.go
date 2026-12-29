//go:build ignore

// gen.go wrote the goldens beside it (peer_ingest_wire_test.go reads them): one
// body per type with every field set, encoded by the protocol package of
// v0.22.0. It runs inside that tag's protocol tree, never inside this one:
//
//	git archive v0.22.0 protocol | tar -x -C <dir>
//	cp gen.go <dir>/protocol/ && cd <dir>/protocol && GOWORK=off go run gen.go <out-dir>
//
// Run at v0.22.0, v0.21.1 and v0.21.0 on 2026-12-10, and again with
// OrderRequest added on 2026-12-11 (OrderIngestRequest's bytes unchanged):
// each time the three runs wrote the same bytes, and those are the files here.
// They are those releases' bytes: never regenerate them from this tree.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"shingo/protocol"
)

func main() {
	out := os.Args[1]
	bodies := map[string]any{
		"OrderIngestRequest": protocol.OrderIngestRequest{
			OrderUUID: "00000000-0000-4000-8000-000000000003", PayloadCode: "SYN-PART-A", BinLabel: "SYN-BIN-1",
			BinID: 31, BinEpoch: 4, SourceNode: "SYN-LINE", Quantity: 47,
			Manifest:   []protocol.IngestManifestItem{{PartNumber: "SYN-PART-A", Quantity: 47, Description: "syn part"}},
			ProducedAt: "2026-01-02T03:04:05Z", DeclaredQty: 50, CalledBy: "syn-person",
			OrderID: "00000000-0000-4000-8000-000000000004",
		},
		"OrderRequest": func() protocol.OrderRequest {
			remaining := 9
			return protocol.OrderRequest{
				OrderUUID: "00000000-0000-4000-8000-000000000005", OrderType: protocol.OrderTypeMove,
				PayloadCode: "SYN-PART-A", PayloadDesc: "syn part", Quantity: 1,
				DeliveryNode: "SYN-OUT", SourceNode: "SYN-LINE", Priority: 2, ProcessNode: "SYN-LINE",
				RetrieveEmpty: true, Want: protocol.Layers(2), RemainingUOP: &remaining, SkipAutoConfirm: true,
				OriginID: "00000000-0000-4000-8000-000000000006", OriginClass: "syn-class",
				BinID: 31, QualityHoldBy: "syn-person",
			}
		}(),
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		panic(err)
	}
	for name, body := range bodies {
		b, err := json.Marshal(body)
		if err != nil {
			panic(err)
		}
		if err := os.WriteFile(filepath.Join(out, name+".json"), append(b, '\n'), 0o644); err != nil {
			panic(err)
		}
		fmt.Println(name, len(b))
	}
}
