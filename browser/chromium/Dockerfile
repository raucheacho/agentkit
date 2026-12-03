# syntax=docker/dockerfile:1
# Image du navigateur agentkit : Chromium sans écran, piloté par DevTools.
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      chromium fonts-liberation fonts-noto-color-emoji fonts-dejavu-core ca-certificates socat iptables iproute2 \
    && rm -rf /var/lib/apt/lists/* \
    && useradd -m -u 1000 navigateur

# Chromium n'écoute que sur 127.0.0.1 ; socat publie DevTools sur le port 9222
# du conteneur, seul point d'entrée (publié sur 127.0.0.1 de l'hôte).
COPY --chmod=755 <<'SH' /usr/local/bin/agentkit-browser
#!/bin/sh
set -eu
rm -rf /tmp/profil && mkdir -p /tmp/profil
socat TCP-LISTEN:9222,fork,reuseaddr TCP:127.0.0.1:9223 &
exec chromium --headless=new --no-sandbox --disable-gpu --disable-dev-shm-usage \
  --remote-debugging-address=127.0.0.1 --remote-debugging-port=9223 --user-data-dir=/tmp/profil \
  --no-first-run --no-default-browser-check --disable-background-networking --disable-sync --mute-audio \
  about:blank
SH

# Réseau : Internet public seulement (conteneur voisin avec NET_ADMIN). Les
# réponses aux connexions entrantes (DevTools depuis l'hôte) restent permises.
COPY --chmod=755 <<'SH' /usr/local/bin/agentkit-network
#!/bin/sh
set -eu
rm -f /tmp/network-ready
ip6tables -P OUTPUT DROP; ip6tables -A OUTPUT -o lo -j ACCEPT
iptables -A OUTPUT -o lo -j ACCEPT
iptables -A OUTPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
for r in 0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.0.0.0/24 192.0.2.0/24 \
         192.88.99.0/24 192.168.0.0/16 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 224.0.0.0/3; do
  iptables -A OUTPUT -d "$r" -j REJECT
done
# DevTools ne répond qu'à l'hôte (la passerelle), pas aux autres conteneurs.
gw=$(ip route | awk '/^default/ {print $3; exit}')
iptables -A INPUT -p tcp --dport 9222 ! -s "$gw" -j REJECT
touch /tmp/network-ready
exec sleep infinity
SH

USER navigateur
CMD ["/usr/local/bin/agentkit-browser"]
