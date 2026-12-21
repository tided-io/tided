cask "tided" do
  arch arm: "arm64", intel: "amd64"

  version "0.1.0"
  sha256 arm:   "REPLACE_WITH_DARWIN_ARM64_SHA256",
         intel: "REPLACE_WITH_DARWIN_AMD64_SHA256"

  url "https://github.com/tided-io/tided/releases/download/v#{version}/tided_#{version}_darwin_#{arch}.tar.gz"
  name "TIDED"
  desc "Local context keeper CLI, daemon, and bounded read-only MCP server"
  homepage "https://tided.io"

  binary "tided"

  caveats <<~EOS
    To run the TIDED background keeper daemon as a per-user launchd agent (no root):
      tided install

    To stop and remove the agent while keeping your local store:
      tided uninstall
  EOS
end
