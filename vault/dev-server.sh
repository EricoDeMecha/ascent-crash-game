#!/bin/sh
# Vault for development, started by docker compose.
#
# A real server with file storage in a volume, so the transit key survives
# restarts (`vault server -dev` keeps everything in memory, and a game sealed
# by it could never be opened again). On first start it initializes Vault
# with a single unseal key and keeps that key and the root token in the same
# volume, which is acceptable only for development: production Vault is
# unsealed by its operators or by a cloud KMS, and nobody keeps a root token.
#
# It then sets up what the keeper needs and nothing more:
#   - the transit engine, with the key crash-chain;
#   - a policy that may only encrypt and decrypt with that key;
#   - a token with only that policy, with the fixed id dev-keeper-token.
set -eu

cat > /tmp/vault.hcl <<'EOF'
storage "file" {
  path = "/vault/file"
}
listener "tcp" {
  address     = "0.0.0.0:8200"
  tls_disable = true
}
disable_mlock = true
ui            = false
EOF

vault server -config=/tmp/vault.hcl &
server=$!
trap 'kill -TERM $server; wait $server' TERM INT

export VAULT_ADDR=http://127.0.0.1:8200
# vault status exits 0 when unsealed, 2 when sealed, 1 when it cannot connect.
until vault status >/dev/null 2>&1 || [ $? -eq 2 ]; do sleep 0.2; done

init=/vault/file/dev-init.txt
if [ ! -s "$init" ]; then
  vault operator init -key-shares=1 -key-threshold=1 > "$init.tmp"
  mv "$init.tmp" "$init"
  echo "vault: initialized"
fi
vault operator unseal "$(sed -n 's/^Unseal Key 1: //p' "$init")" >/dev/null
VAULT_TOKEN=$(sed -n 's/^Initial Root Token: //p' "$init")
export VAULT_TOKEN

vault secrets list | grep -q '^transit/' || vault secrets enable transit >/dev/null
vault read transit/keys/crash-chain >/dev/null 2>&1 || vault write -f transit/keys/crash-chain >/dev/null
vault policy write crash-keeper - >/dev/null <<'EOF'
path "transit/encrypt/crash-chain" { capabilities = ["update"] }
path "transit/decrypt/crash-chain" { capabilities = ["update"] }
EOF
# 32 days, Vault's default maximum. A restart makes it again once it expires.
vault token lookup dev-keeper-token >/dev/null 2>&1 ||
  vault token create -id=dev-keeper-token -policy=crash-keeper -no-default-policy -orphan -ttl=768h >/dev/null

touch /tmp/ready
echo "vault: ready at http://127.0.0.1:8200; the keeper's token is dev-keeper-token"
wait $server
