self:
{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.services.gh-gate;
  inherit (lib) mkOption types;
in
{
  options.services.gh-gate = {
    enable = lib.mkEnableOption "gh-gate-server";

    package = mkOption {
      type = types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.gh-gate;
      defaultText = lib.literalExpression "gh-gate.packages.\${system}.gh-gate";
      description = "Package providing gh-gate-server.";
    };

    uiListen = mkOption {
      type = types.str;
      default = "127.0.0.1:8470";
      description = ''
        Address and port of the approval UI (plain HTTP). Place behind a
        TLS-terminating reverse proxy and keep agents off this listener.
      '';
    };

    apiListen = mkOption {
      type = types.str;
      default = "127.0.0.1:8471";
      description = "Address and port of the agent API. Plain HTTP.";
    };

    trustedProxies = mkOption {
      type = types.listOf types.str;
      default = [ ];
      example = [
        "127.0.0.1"
        "::1"
      ];
      description = ''
        IPs or CIDR prefixes trusted for X-Forwarded-For. When empty, the TCP
        peer address is always used. Set this behind a reverse proxy.
      '';
    };

    tokenFile = mkOption {
      type = types.str;
      description = "File holding the owner's GitHub token (fine-grained PAT).";
    };

    uiUser = mkOption {
      type = types.str;
      description = "Approval UI username.";
    };

    uiPasswordHashFile = mkOption {
      type = types.str;
      description = ''
        File holding the argon2id hash of the UI password, generated with
        `gh-gate-server hash-password`.
      '';
    };

    commitName = mkOption {
      type = types.str;
      description = "Required author and committer name for pushed commits.";
    };

    commitEmail = mkOption {
      type = types.str;
      description = "Required author and committer email for pushed commits.";
    };

    requestExpiry = mkOption {
      type = types.str;
      default = "24h";
      description = "How long a pending request stays open (Go duration).";
    };

    reservationExpiry = mkOption {
      type = types.str;
      default = "1h";
      description = "How long a push reservation waits for upload (Go duration).";
    };

    maxPending = mkOption {
      type = types.ints.positive;
      default = 20;
      description = "Maximum number of requests waiting for a decision or an upload.";
    };

    maxPackBytes = mkOption {
      type = types.ints.positive;
      default = 200 * 1024 * 1024;
      description = "Maximum pack size accepted per push.";
    };

    maxAttachmentBytes = mkOption {
      type = types.ints.positive;
      default = 100 * 1024 * 1024;
      description = "Maximum total size of attachments per request.";
    };

    retention = mkOption {
      type = types.str;
      default = "720h";
      description = ''
        Retention period for staging repos and attachments after completion
        (Go duration). Request metadata is kept indefinitely.
      '';
    };

    secureCookie = mkOption {
      type = types.bool;
      default = true;
      description = ''
        Set the Secure flag on the session cookie. Disable only when the UI is
        reached over plain HTTP on a trusted network.
      '';
    };

    stateDir = mkOption {
      type = types.str;
      default = "/var/lib/gh-gate";
      description = "State directory. Must be below /var/lib.";
    };

    tailscale = {
      enable = mkOption {
        type = types.bool;
        default = false;
        description = ''
          Record each caller's tailnet node name alongside its IP using
          tailscaled's LocalAPI WhoIs (works with Tailscale and headscale).
          Requesters still authenticate by API key.
        '';
      };
      socket = mkOption {
        type = types.str;
        default = "/var/run/tailscale/tailscaled.sock";
        description = "tailscaled LocalAPI socket.";
      };
    };

    github = {
      apiUrl = mkOption {
        type = types.str;
        default = "https://api.github.com";
        description = "GitHub REST API base URL. Override only for testing or GHES.";
      };
      uploadsUrl = mkOption {
        type = types.str;
        default = "https://uploads.github.com";
        description = "GitHub uploads base URL. Override only for testing or GHES.";
      };
      gitUrl = mkOption {
        type = types.str;
        default = "https://github.com";
        description = "GitHub git repository base URL. Override only for testing or GHES.";
      };
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = lib.hasPrefix "/var/lib/" cfg.stateDir;
        message = "services.gh-gate.stateDir must be below /var/lib";
      }
    ];

    systemd.services.gh-gate = {
      description = "gh-gate approval service";
      wantedBy = [ "multi-user.target" ];
      after = [ "network-online.target" ] ++ lib.optional cfg.tailscale.enable "tailscaled.service";
      wants = [ "network-online.target" ];
      serviceConfig = {
        ExecStart = lib.escapeShellArgs (
          [
            "${cfg.package}/bin/gh-gate-server"
            "-ui-listen=${cfg.uiListen}"
            "-api-listen=${cfg.apiListen}"
            "-trusted-proxies=${lib.concatStringsSep "," cfg.trustedProxies}"
            "-token-file=%d/token"
            "-ui-user=${cfg.uiUser}"
            "-ui-password-hash-file=%d/password-hash"
            "-commit-name=${cfg.commitName}"
            "-commit-email=${cfg.commitEmail}"
            "-request-expiry=${cfg.requestExpiry}"
            "-reservation-expiry=${cfg.reservationExpiry}"
            "-max-pending=${toString cfg.maxPending}"
            "-max-pack-bytes=${toString cfg.maxPackBytes}"
            "-max-attachment-bytes=${toString cfg.maxAttachmentBytes}"
            "-retention=${cfg.retention}"
            "-secure-cookie=${lib.boolToString cfg.secureCookie}"
            "-state-dir=${cfg.stateDir}"
            "-github-api-url=${cfg.github.apiUrl}"
            "-github-uploads-url=${cfg.github.uploadsUrl}"
            "-github-git-url=${cfg.github.gitUrl}"
          ]
          ++ lib.optionals cfg.tailscale.enable [
            "-tailscale"
            "-tailscale-socket=${cfg.tailscale.socket}"
          ]
        );
        # Credentials are copied so root-only secret files (sops-nix, agenix)
        # stay readable to the dynamic user.
        LoadCredential = [
          "token:${cfg.tokenFile}"
          "password-hash:${cfg.uiPasswordHashFile}"
        ];
        DynamicUser = true;
        StateDirectory = lib.removePrefix "/var/lib/" cfg.stateDir;
        StateDirectoryMode = "0750";
        Restart = "on-failure";
        NoNewPrivileges = true;
        PrivateTmp = true;
        PrivateDevices = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectControlGroups = true;
        RestrictAddressFamilies = [
          "AF_UNIX"
          "AF_INET"
          "AF_INET6"
        ];
        RestrictNamespaces = true;
        LockPersonality = true;
        SystemCallArchitectures = "native";
        UMask = "0027";
      };
    };
  };
}
