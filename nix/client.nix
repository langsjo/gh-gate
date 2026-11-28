self:
{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.programs.gh-gate;
in
{
  options.programs.gh-gate = {
    enable = lib.mkEnableOption "the gh-gate agent CLI";

    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.gh-gate;
      defaultText = lib.literalExpression "gh-gate.packages.\${system}.gh-gate";
      description = "Package providing the gh-gate CLI.";
    };

    url = lib.mkOption {
      type = lib.types.str;
      example = "https://gate.example.net:8471";
      description = "Base URL of the gate's agent API.";
    };
  };

  config = lib.mkIf cfg.enable {
    environment.systemPackages = [
      (pkgs.writeShellScriptBin "gh-gate" ''
        exec ${lib.getExe cfg.package} --url ${lib.escapeShellArg cfg.url} "$@"
      '')
    ];
  };
}
