# Child replay reference vectors

`child-replay-stage-one.json` records one continuous collection per fixture.
The generator uses the stage-one collector, then calculates the commitment and
proof with a dense tree. A separate SDK session supplies each active chunk's
end state.

Run these commands with Bash from the root of the node repository. Set
`CARTESI_STAGE_ONE_SDK` to the absolute path of the Cartesi Machine SDK 0.23.0
installation.

```bash
set -euo pipefail
: "${CARTESI_STAGE_ONE_SDK:?set this to the SDK installation path}"
vector_dir="$PWD/pkg/machine/testdata"
archive_dir=$(mktemp -d)
trap 'rm -rf "$archive_dir"' EXIT

git archive 7078178d5182e5606e1bbba351a9ff464125079c go.mod go.sum pkg internal | tar -x -C "$archive_dir"
cp "$vector_dir/generate_stage_one_test.go" "$archive_dir/pkg/machine/"
cd "$archive_dir"

# The test program needs more than the original 4096 bytes of fixture RAM.
python3 - <<'PY'
from pathlib import Path

path = Path("pkg/machine/dispute_samples_equivalence_test.go")
source = path.read_text()
old = '''\tconfig := fmt.Sprintf(`{"processor":{"registers":{"pc":%d,"htif":{"iyield":3}}},`+
\t\t`"ram":{"length":4096},"cmio":{"rx_buffer":{},"tx_buffer":{}}}`, ramStart)'''
new = '''\tramLength := max(4096, 4096*((4*(max(automaticAt, fixedAt)+2)+4095)/4096))
\tconfig := fmt.Sprintf(`{"processor":{"registers":{"pc":%d,"htif":{"iyield":3}}},`+
\t\t`"ram":{"length":%d},"cmio":{"rx_buffer":{},"tx_buffer":{}}}`, ramStart, ramLength)'''
assert source.count(old) == 1
path.write_text(source.replace(old, new))
PY

export CARTESI_JSONRPC_MACHINE="$CARTESI_STAGE_ONE_SDK/bin/cartesi-jsonrpc-machine"
export CGO_ENABLED=1 CGO_CFLAGS="-I$CARTESI_STAGE_ONE_SDK/include" CGO_LDFLAGS="-L$CARTESI_STAGE_ONE_SDK/lib"
export STAGE_ONE_VECTORS="$archive_dir/stage-one.json"
go test -p 1 -count=1 -v -ldflags "-r $CARTESI_STAGE_ONE_SDK/lib" ./pkg/machine -run '^TestGenerateStageOneReplayOracle$'
cmp "$STAGE_ONE_VECTORS" "$vector_dir/child-replay-stage-one.json"
shasum -a 256 "$STAGE_ONE_VECTORS" "$vector_dir/child-replay-stage-one.json"
```
