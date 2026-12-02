$ErrorActionPreference = 'Continue'
function SmnNum([string]$s) {
    if ($s -match '^SMN_(\d+)$') { return [int]$Matches[1] }
    return -1
}
$raw = (Invoke-WebRequest -Uri "http://10.222.10.19:8083/api/orders?limit=1500" -UseBasicParsing -TimeoutSec 120).Content
$all = $raw | ConvertFrom-Json
$win = $all | Where-Object { $_.created_at -ge "2026-11-16T00:00:00" -and $_.created_at -lt "2026-11-21T00:00:00" }
Write-Output "orders Nov 16-20: $($win.Count)"

$results = @()
foreach ($ord in $win) {
    $legs = @()
    if ($ord.steps_json) {
        try { $steps = $ord.steps_json | ConvertFrom-Json } catch { $steps = @() }
        $pendingPickup = $null
        foreach ($st in $steps) {
            if ($st.action -eq 'pickup') { $pendingPickup = [string]$st.node }
            elseif ($st.action -eq 'dropoff' -and $pendingPickup) {
                $legs += ,@($pendingPickup, [string]$st.node)
                $pendingPickup = $null
            }
        }
    }
    if ($legs.Count -eq 0 -and $ord.source_node -and $ord.delivery_node) {
        $legs += ,@([string]$ord.source_node, [string]$ord.delivery_node)
    }
    foreach ($leg in $legs) {
        $a = SmnNum $leg[0]; $b = SmnNum $leg[1]
        if ($a -ge 14 -and $a -le 34 -and $b -ge 3 -and $b -le 12 -and $ord.payload_code) {
            $results += [PSCustomObject]@{
                id = $ord.id
                created = ([string]$ord.created_at).Substring(5,11)
                type = $ord.order_type
                status = $ord.status
                origin = $ord.origin_class
                robot = $ord.robot_id
                payload = $ord.payload_code
                leg = "$($leg[0]) -> $($leg[1])"
            }
        }
    }
}
Write-Output "=== loaded carriers moved SMN14-34 -> SMN3-12: $($results.Count) ==="
$results | Sort-Object created | ForEach-Object {
    "#$($_.id)  $($_.created)  $($_.type)/$($_.status)  $($_.origin)  $($_.leg)  payload='$($_.payload)'  robot=$($_.robot)"
}
