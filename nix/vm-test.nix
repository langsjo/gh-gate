self:
{ pkgs, ... }:

let
  inherit (pkgs.stdenv.hostPlatform) system;
  gh-gate = self.packages.${system}.gh-gate;
  fake = self.packages.${system}.fake-github;
  passwordHash = pkgs.runCommand "gh-gate-test-password-hash" { } ''
    echo secret | ${gh-gate}/bin/gh-gate-server hash-password > $out
  '';
in
{
  name = "gh-gate";

  nodes.gate = {
    imports = [
      self.nixosModules.server
      self.nixosModules.client
    ];
    environment.systemPackages = [
      pkgs.git
      pkgs.curl
    ];

    systemd.services.fake-github = {
      wantedBy = [ "multi-user.target" ];
      before = [ "gh-gate.service" ];
      serviceConfig = {
        ExecStart = "${fake}/bin/fake-github -root /var/lib/fakegh -listen 127.0.0.1:9000 -token test-token";
        StateDirectory = "fakegh";
      };
    };

    services.gh-gate = {
      enable = true;
      tokenFile = "${pkgs.writeText "token" "test-token"}";
      uiUser = "owner";
      uiPasswordHashFile = "${passwordHash}";
      commitName = "Gate Owner";
      commitEmail = "owner@example.com";
      secureCookie = false;
      github = {
        apiUrl = "http://127.0.0.1:9000";
        uploadsUrl = "http://127.0.0.1:9000";
        gitUrl = "http://127.0.0.1:9000/git";
      };
    };

    programs.gh-gate = {
      enable = true;
      url = "http://127.0.0.1:8471";
      keyFile = "/tmp/gh-gate-key";
    };
  };

  testScript = ''
    import re

    fields = "--thread vm --project gh-gate --why vm-test --model none"
    ui = "http://127.0.0.1:8470"

    def match(pattern: str, text: str) -> str:
        m = re.search(pattern, text)
        assert m is not None, f"{pattern} not found in {text}"
        return m.group(1)

    def request_id(out: str) -> int:
        return int(match(r"request #(\d+)", out))

    def approve(req: int) -> None:
        page = gate.succeed(f"curl -sf -b /tmp/cookies {ui}/requests/{req}")
        csrf = match(r'name="csrf" value="([^"]+)"', page)
        content = match(r'name="hash" value="([^"]+)"', page)
        code = gate.succeed(
            f"curl -s -o /dev/null -w '%{{http_code}}' -b /tmp/cookies "
            f"-d csrf={csrf} -d hash={content} {ui}/requests/{req}/approve"
        )
        assert code == "303", f"approve returned {code}"

    start_all()
    gate.wait_for_unit("fake-github.service")
    gate.wait_for_unit("gh-gate.service")
    for port in (8470, 8471, 9000):
        gate.wait_for_open_port(port)

    gate.succeed(
        "git init -q --bare -b main /var/lib/fakegh/owner/repo.git",
        "git init -q -b main /tmp/seed",
        "git -C /tmp/seed -c user.name=Else -c user.email=else@example.com commit -q --allow-empty -m initial",
        "git -C /tmp/seed push -q /var/lib/fakegh/owner/repo.git main",
        "git clone -q /var/lib/fakegh/owner/repo.git /tmp/agent",
        "git -C /tmp/agent config user.name 'Gate Owner'",
        "git -C /tmp/agent config user.email owner@example.com",
        "echo hello > /tmp/agent/hello.txt",
        "git -C /tmp/agent add hello.txt",
        "git -C /tmp/agent commit -q -m hello",
    )

    code = gate.succeed(
        f"curl -s -o /dev/null -w '%{{http_code}}' -c /tmp/cookies -d username=owner -d password=secret {ui}/login"
    )
    assert code == "303", f"login returned {code}"

    with subtest("an API key is created in the UI and required"):
        out = gate.fail("gh-gate list 2>&1")
        assert "API key" in out, out
        page = gate.succeed(f"curl -sf -b /tmp/cookies {ui}/keys")
        csrf = match(r'name="csrf" value="([^"]+)"', page)
        page = gate.succeed(f"curl -sf -b /tmp/cookies -d csrf={csrf} -d name=vm-agent {ui}/keys")
        gate.succeed(f"printf '%s\\n' {match(r'(ghgate_[0-9a-f]+)', page)} > /tmp/gh-gate-key")
        gate.succeed("gh-gate list")
        code = gate.succeed("curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:8471/api/requests")
        assert code == "401", f"keyless call returned {code}"

    with subtest("push is stored, approved in the UI and executed"):
        out = gate.succeed(f"cd /tmp/agent && gh-gate push owner/repo HEAD:main {fields}")
        req = request_id(out)
        before = gate.succeed("git --git-dir /var/lib/fakegh/owner/repo.git rev-parse main").strip()
        local = gate.succeed("git -C /tmp/agent rev-parse HEAD").strip()
        assert before != local, "pushed before approval"
        approve(req)
        out = gate.succeed(f"gh-gate wait {req}")
        remote = gate.succeed("git --git-dir /var/lib/fakegh/owner/repo.git rev-parse main").strip()
        assert remote == local and local in out, out

    with subtest("the hook refuses commits with another identity"):
        gate.succeed("git -C /tmp/agent -c user.name=Agent -c user.email=agent@example.com commit -q --allow-empty -m wrong")
        out = gate.fail(f"cd /tmp/agent && gh-gate push owner/repo HEAD:main {fields} 2>&1")
        assert "must be authored and committed by Gate Owner <owner@example.com>" in out, out

    with subtest("the agent API serves no UI"):
        gate.fail("curl -sf http://127.0.0.1:8471/")
        gate.fail("curl -sf http://127.0.0.1:8471/login")

    with subtest("pending requests survive a restart"):
        out = gate.succeed(f"gh-gate issue create owner/repo --title persisted {fields}")
        req = request_id(out)
        gate.systemctl("restart gh-gate.service")
        gate.wait_for_unit("gh-gate.service")
        gate.wait_for_open_port(8470)
        gate.wait_for_open_port(8471)
        approve(req)
        out = gate.succeed(f"gh-gate wait {req}")
        assert "/issues/1" in out, out
  '';
}
