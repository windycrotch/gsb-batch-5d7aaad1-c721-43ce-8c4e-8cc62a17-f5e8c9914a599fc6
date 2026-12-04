class Imece < Formula
  desc "Coding agents working together across machines, peer to peer"
  homepage "https://github.com/c1982/imece"
  url "https://github.com/c1982/imece/releases/download/v1.6.0/imece-darwin-arm64.tar.gz"
  sha256 "04f50099ece4d49eb59906f9346aa388c4bb9c61e839094394cfda7fa1f8953c"
  license "MIT"

  livecheck do
    url :stable
    strategy :github_latest
  end

  depends_on arch: :arm64
  depends_on macos: :ventura

  def install
    # imece loads libstoolap from the directory of its real path (symlinks
    # resolved), so the two files stay together in libexec.
    libexec.install "imece", "libstoolap.dylib"
    bin.install_symlink libexec/"imece"
    prefix.install "LICENSE-stoolap", "README.txt"
  end

  # The app writes its page address, token included, into this log.
  post_install_steps do
    mkdir_p "log/imece", base: :var
    set_permissions "log/imece", "0700", base: :var
  end

  def caveats
    <<~EOS
      To run imece in the background from login on:
        brew services start imece
      Then open its page with:
        imece app --attach

      If you installed imece before with install.sh, remove that copy first:
        curl -fsSL https://raw.githubusercontent.com/c1982/imece/main/install/uninstall.sh | sh
      It keeps your network and node key in ~/.imece.
    EOS
  end

  service do
    run [opt_bin/"imece", "app", "--no-open", "--start"]
    keep_alive successful_exit: false
    log_path var/"log/imece/app.log"
    error_log_path var/"log/imece/app.log"
  end

  test do
    # init opens the node's database, so it loads libstoolap; it needs no network.
    system bin/"imece", "init", "--dir", testpath/"node", "--name", "brewtest"
    assert_path_exists testpath/"node"
  end
end
