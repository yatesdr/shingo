$ErrorActionPreference = 'Continue'
function SmnNum([string]$s) {
    if ($s -match '^SMN_(\d+)$') { return [int]$Matches[1] }
    return -1
}
function IsRange([int]$n, [int]$lo, [int]$hi) { return ($n -ge $lo -and $n -le $hi) }

$raw = (Invoke-WebRequest -Uri "http://10.222.10.19:8083/api/orders?limit=1500" -UseBasicParsing -TimeoutSec 120).Content
$all = $raw | ConvertFrom-Json
$win = $all | Where-Object { $_.created_at -ge "2026-11-16T00:00:00" -and $_.created_at -lt "2026-11-21T00:00:00" }
Write-Output "orders Nov 16-20: $($win.Count)"

$results = @()
foreach ($ord in $win) {
    # Build the leg list: (pickupNode, dropoffNode, empty) pairs
    $legs = @()
    if ($ord.steps_json) {
        try { $steps = $ord.steps_json | ConvertFrom-Json } catch { $steps = @() }
        $pendingPickup = $null
        $pendingEmpty = $false
        foreach ($st in $steps) {
            if ($st.action -eq 'pickup') { $pendingPickup = [string]$st.node; $pendingEmpty = [bool]$st.empty }
            elseif ($st.action -eq 'dropoff' -and $pendingPickup) {
                $legs += ,@($pendingPickup, [string]$st.node, $pendingEmpty)
                $pendingPickup = $null
            }
        }
    }
    # Top-level fallback for simple orders
    if ($legs.Count -eq 0 -and $ord.source_node -and $ord.delivery_node) {
        $legs += ,@([string]$ord.source_node, [string]$ord.delivery_node, ($_.source_intent -eq 'empty'))
    }

    foreach ($leg in $legs) {
        $a = SmnNum $leg[0]; $b = SmnNum $leg[1]
        $kind = $null
        if ((IsRange $a 14 34) -and (IsRange $b 14 34) -and $a -ne $b) { $kind = 'RESHUFFLE-14to34' }
        elseif ((IsRange $a 14 34) -and (IsRange $b 3 12)) { $kind = 'TO-EMPTIES-3to12' }
        elseif ((IsRange $a 3 12) -and (IsRange $b 14 34)) { $kind = 'FROM-EMPTIES-3to12' }
        if ($kind) {
            $results += [PSCustomObject]@{
                id = $ord.id
                created = ([string]$ord.created_at).Substring(5,11)
                type = $ord.order_type
                status = $ord.status
                robot = $ord.robot_id
                payload = $ord.payload_code
                empty = $leg[2]
                kind = $kind
                leg = "$($leg[0]) -> $($leg[1])"
            }
        }
    }
}

Write-Output "=== matched legs: $($results.Count) ==="
$results | Sort-Object created | ForEach-Object {
    $e = ''; if ($_.empty) { $e = ' [empty]' }
    "#$($_.id)  $($_.created)  $($_.type)/$($_.status)  $($_.kind)  $($_.leg)$e  payload='$($_.payload)'  robot=$($_.robot)"
}
