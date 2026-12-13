// mkdmg 的辅助脚本（osascript -l JavaScript 运行，用 AppKit 画图、用 Foundation 生成书签）。
//   background <标题> <提示1> <提示2> <1x.png> <2x.png>   画 640×400 的 DMG 背景
//   bookmark <文件> <输出>                                写出文件的书签数据（Finder 的 pBBk）
ObjC.import('Cocoa');

var W = 640, H = 400;
// 与 mkdmg 中图标位置一致（窗口内容区坐标，原点在左上）
var APP_X = 160, APPS_X = 480, ICON_Y = 190;

function rgb(hex, a) {
  var n = parseInt(hex.slice(1), 16);
  return $.NSColor.colorWithSRGBRedGreenBlueAlpha(((n >> 16) & 255) / 255, ((n >> 8) & 255) / 255, (n & 255) / 255, a === undefined ? 1 : a);
}

// 以 cy（从上往下）为中心画一行居中的文字
function text(s, size, bold, hex, cy) {
  var font = bold ? $.NSFont.boldSystemFontOfSize(size) : $.NSFont.systemFontOfSize(size);
  var para = $.NSMutableParagraphStyle.alloc.init;
  para.setAlignment(1); // NSTextAlignmentCenter
  var attrs = $.NSDictionary.dictionaryWithObjectsForKeys(
    $([font, rgb(hex), para]),
    $([$.NSFontAttributeName, $.NSForegroundColorAttributeName, $.NSParagraphStyleAttributeName]));
  var str = $(s);
  var h = str.sizeWithAttributes(attrs).height;
  str.drawInRectWithAttributes($.NSMakeRect(16, H - cy - h / 2, W - 32, h), attrs);
}

function draw(title, hint1, hint2) {
  rgb('#F4F6F8').setFill;
  $.NSRectFill($.NSMakeRect(0, 0, W, H));

  text(title, 20, true, '#1D2A33', 58);

  // 从应用图标指向“应用程序”文件夹的箭头
  var y = H - ICON_Y, x1 = APP_X + 92, x2 = APPS_X - 92;
  var p = $.NSBezierPath.bezierPath;
  p.setLineWidth(5);
  p.setLineCapStyle(1);
  p.setLineJoinStyle(1);
  p.moveToPoint($.NSMakePoint(x1, y));
  p.lineToPoint($.NSMakePoint(x2, y));
  p.moveToPoint($.NSMakePoint(x2 - 18, y + 17));
  p.lineToPoint($.NSMakePoint(x2, y));
  p.lineToPoint($.NSMakePoint(x2 - 18, y - 17));
  rgb('#4CC38A').setStroke;
  p.stroke;

  text(hint1, 12, false, '#55646E', 334);
  text(hint2, 12, false, '#55646E', 356);
}

function render(scale, out, args) {
  var rep = $.NSBitmapImageRep.alloc.initWithBitmapDataPlanesPixelsWidePixelsHighBitsPerSampleSamplesPerPixelHasAlphaIsPlanarColorSpaceNameBytesPerRowBitsPerPixel(
    null, W * scale, H * scale, 8, 4, true, false, $.NSDeviceRGBColorSpace, 0, 0);
  rep.setSize($.NSMakeSize(W, H)); // 以点为单位绘制，2x 图自动是 144 dpi
  var ctx = $.NSGraphicsContext.graphicsContextWithBitmapImageRep(rep);
  $.NSGraphicsContext.saveGraphicsState;
  $.NSGraphicsContext.setCurrentContext(ctx);
  draw(args[0], args[1], args[2]);
  ctx.flushGraphics;
  $.NSGraphicsContext.restoreGraphicsState;
  var png = rep.representationUsingTypeProperties($.NSBitmapImageFileTypePNG, $());
  if (!png.writeToFileAtomically($(out), true)) throw new Error('写入失败：' + out);
}

function run(argv) {
  if (argv[0] === 'background') {
    render(1, argv[4], argv.slice(1, 4));
    render(2, argv[5], argv.slice(1, 4));
    return;
  }
  if (argv[0] === 'bookmark') {
    var url = $.NSURL.fileURLWithPath($(argv[1]));
    var data = url.bookmarkDataWithOptionsIncludingResourceValuesForKeysRelativeToURLError(0, $(), $(), null);
    if (data.isNil() || !data.writeToFileAtomically($(argv[2]), true)) throw new Error('生成书签失败：' + argv[1]);
    return;
  }
  throw new Error('用法：background … | bookmark …');
}
