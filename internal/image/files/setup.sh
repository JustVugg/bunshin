#!/bin/sh
# Turns a bare Debian root into the bunshin desktop image. Runs as root inside the
# builder machine, with the network going through the host proxy.
set -eu
export DEBIAN_FRONTEND=noninteractive
export http_proxy=http://127.0.0.1:3128 https_proxy=http://127.0.0.1:3128

# No services start during installation: there is no init system here to start them.
printf '#!/bin/sh\nexit 101\n' > /usr/sbin/policy-rc.d
chmod +x /usr/sbin/policy-rc.d
echo 'Acquire::http::Proxy "http://127.0.0.1:3128"; Acquire::https::Proxy "http://127.0.0.1:3128";' > /etc/apt/apt.conf.d/90bunshin

apt-get update
apt-get install -y --no-install-recommends \
  xvfb openbox tint2 firefox-esr xterm \
  fonts-dejavu-core fonts-liberation fonts-noto-color-emoji fonts-wqy-zenhei \
  ca-certificates curl procps dbus-x11 libpci3 libegl1 libgl1-mesa-dri

id agent >/dev/null 2>&1 || useradd -m -s /bin/bash -u 1000 agent

# Firefox: use the proxy, and stay quiet (no first-run pages, updates or telemetry).
mkdir -p /etc/firefox/policies
cat > /etc/firefox/policies/policies.json <<'JSON'
{
  "policies": {
    "Proxy": {"Mode": "manual", "HTTPProxy": "127.0.0.1:3128", "UseHTTPProxyForAllProtocols": true, "Locked": true},
    "DisableAppUpdate": true,
    "DisableTelemetry": true,
    "DisableFirefoxStudies": true,
    "DisablePocket": true,
    "DontCheckDefaultBrowser": true,
    "NoDefaultBookmarks": true,
    "OverrideFirstRunPage": "",
    "OverridePostUpdatePage": "",
    "Homepage": {"URL": "about:blank", "StartPage": "none"},
    "NewTabPage": false,
    "UserMessaging": {"ExtensionRecommendations": false, "FeatureRecommendations": false, "SkipOnboarding": true, "MoreFromMozilla": false},
    "Preferences": {
      "browser.aboutConfig.showWarning": {"Value": false, "Status": "locked"},
      "browser.tabs.warnOnClose": {"Value": false, "Status": "default"},
      "browser.shell.checkDefaultBrowser": {"Value": false, "Status": "locked"},
      "datareporting.policy.dataSubmissionPolicyBypassNotification": {"Value": true, "Status": "locked"}
    }
  }
}
JSON

# Openbox: windows open maximized and without decorations, as on a kiosk.
mkdir -p /home/agent/.config/openbox
cat > /home/agent/.config/openbox/rc.xml <<'XML'
<?xml version="1.0" encoding="UTF-8"?>
<openbox_config xmlns="http://openbox.org/3.4/rc">
  <focus><focusNew>yes</focusNew><followMouse>no</followMouse></focus>
  <desktops><number>1</number></desktops>
  <applications>
    <application class="firefox*"><maximized>true</maximized></application>
    <application class="Firefox*"><maximized>true</maximized></application>
  </applications>
</openbox_config>
XML
chown -R agent:agent /home/agent

apt-get clean
rm -rf /var/lib/apt/lists/* /var/cache/apt/*.bin /usr/sbin/policy-rc.d
echo bunshin > /etc/hostname
echo "setup finished"
