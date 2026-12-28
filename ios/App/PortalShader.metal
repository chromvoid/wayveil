#include <metal_stdlib>
using namespace metal;

// Matches PortalEffect.Uniforms: 256 bytes, tilt at 32, logoRect at 48, press at 68, packets at 80, light at 176,
// traffic at 192, ripples at 208.
struct PortalUniforms {
    float2 resolution;
    float scale;
    float time;
    float power;
    float busy;
    // close runs 0..1 after the tunnel goes dark (1 when idle); impact counts seconds since it connected.
    float close;
    float impact;
    // x > 0 when the right edge turns away from the viewer, y > 0 when the top edge does.
    float2 tilt;
    // The two logo crescents part along the glyph's x axis by split, turn together by spin, and smear by spinBlur.
    float split;
    float spin;
    float4 logoRect;
    float spinBlur;
    // Eases to 1 while a finger is down on the button.
    float press;
    float style;
    float flash;
    // The traffic packets, placed by PortalTraffic: the unit vector to each head, and in z how fast its tail fades.
    // The two sets of three travel in opposite directions.
    float4 packets[6];
    // The portal's one light, placed by PortalLight: the unit vector towards it (x right, y up, z towards the viewer),
    // and in w how far tilt has drawn it down.
    float4 light;
    // Connected traffic, placed by PortalFlow: 0 when there is none, 1 from about 2 MB/s on a logarithmic scale; drift is
    // the accumulated travel of the animation.
    float traffic;
    float drift;
    // Rises and falls about twelve times a minute while connected, 0...1.
    float breath;
    float unfold;
    // Ripples from traffic at the rim, placed by PortalFlow: the unit vector to where each fell on the rim,
    // its age in seconds, and its strength, 0 once it has died away.
    float4 ripples[3];
};

struct PortalVertex {
    float4 position [[position]];
};

vertex PortalVertex portalVertex(uint index [[vertex_id]]) {
    const float2 positions[] = {float2(-1, -1), float2(3, -1), float2(-1, 3)};
    return {float4(positions[index], 0, 1)};
}

constant float PI = 3.14159265;
constexpr sampler logoSampler(coord::normalized, address::clamp_to_edge, filter::linear);
constexpr sampler noiseSampler(coord::normalized, address::repeat, filter::linear);
float hash(float2 p) {
  p = fract(p * float2(123.34, 456.21));
  p += dot(p, p + 45.32);
  return fract(p.x * p.y);
}
// Four octaves of value noise, baked by PortalNoise into a texture of 16 noise cells to a side.
float fbm(texture2d<float> noise, float2 p) {
  return noise.sample(noiseSampler, p / 16.0).r;
}
float sat(float x) { return clamp(x, 0.0, 1.0); }
float2 axis(float a) { return float2(cos(a), sin(a)); }
float2 twice(float2 n) { return float2(n.x * n.x - n.y * n.y, 2.0 * n.x * n.y); }
float band(float d, float width) { return exp(-d * d / (width * width)); }
float2 turn(float2 v, float a) {
  float c = cos(a), s = sin(a);
  return float2(c * v.x - s * v.y, s * v.x + c * v.y);
}
// Each crescent of the C2 glyph lies wholly on one side of its vertical axis.
float logoHalf(texture2d<float> logoMask, float2 glyph, float side, float spin, float gap) {
  float2 q = turn(glyph, -spin) - float2(side * gap, 0.0);
  if (side * q.x < 0.0 || abs(q.x) > 1.0 || abs(q.y) > 1.0) return 0.0;
  return logoMask.sample(logoSampler, float2(0.5 + 0.5 * q.x, 0.5 - 0.5 * q.y)).a;
}
float logoHalves(texture2d<float> logoMask, float2 glyph, float spin, float gap) {
  return logoHalf(logoMask, glyph, 1.0, spin, gap) + logoHalf(logoMask, glyph, -1.0, spin, gap);
}
float logoCover(texture2d<float> logoMask, float2 glyph, float spin, float blur, float gap) {
  if (blur == 0.0) return min(logoHalves(logoMask, glyph, spin, gap), 1.0);
  float mask = 0.0;
  for (int i = -1; i <= 1; i++) {
    mask += (i == 0 ? 0.5 : 0.25) * logoHalves(logoMask, glyph, spin + float(i) * blur, gap);
  }
  return min(mask, 1.0);
}
fragment half4 portalFragment(PortalVertex input [[stage_in]], constant PortalUniforms &uniforms [[buffer(0)]],
                              texture2d<float> logoMask [[texture(0)]], texture2d<float> noise [[texture(2)]]) {
    float2 position = input.position.xy;
    float2 uResolution = uniforms.resolution;
    float uScale = uniforms.scale;
    float uTime = uniforms.time;
    float uPower = uniforms.power;
    float uBusy = uniforms.busy;
    float uClose = uniforms.close;
    float uImpact = uniforms.impact;
    float2 uTilt = uniforms.tilt;
    float uSplit = uniforms.split;
    float uSpin = uniforms.spin;
    float uSpinBlur = uniforms.spinBlur;
    float uPress = uniforms.press;
    float uStyle = uniforms.style;
    float uFlash = uniforms.flash;
    float uUnfold = uniforms.unfold;
    float4 uLogoRect = uniforms.logoRect;
    float4 uLight = uniforms.light;
    float uTraffic = uniforms.traffic;
    float uDrift = uniforms.drift;
    float uBreath = uniforms.breath;
  float2 rawPosition = (2.0 * float2(position.x, uResolution.y - position.y) - uResolution) / min(uResolution.x, uResolution.y);
  float opacity = 1.0 - smoothstep(0.88, 1.0, length(rawPosition));
  if (opacity <= 0.0) return half4(0.0);
  float2 p = rawPosition * uScale;
  float t = uTime;
  float2 logoCenter = uLogoRect.xy + uLogoRect.zw * 0.5;
  float2 logoP = (2.0 * float2(logoCenter.x, uResolution.y - logoCenter.y) - uResolution)
    / min(uResolution.x, uResolution.y) * uScale;
  // The ring and the logo's shadow lie on a plane behind the logo, so tilting slides that plane one way and the logo
  // the other. From here on p and logoP are coordinates in the ring's plane.
  p += uTilt * 0.018;
  logoP += uTilt * 0.039;
  // The portal's one light, placed by PortalLight: it circles slowly and leans towards the edge that turned to the viewer.
  float3 light = uLight.xyz;
  float lean = uLight.w;
  // Work in ring radii. The logo, press and closing wave stay in the original button coordinates.
  float opening = uImpact;
  float impacting = opening < 2.5 ? 1.0 : 0.0;
  float closeActive = uClose < 1.0 ? 1.0 : 0.0;
  float closing = uClose * closeActive;
  float squeeze = sin(PI * smoothstep(0.0, 0.7, closing)) * closeActive;
  float radius = 0.588 - 0.06 * squeeze - 0.014 * uPress;
  float2 pos = p / radius;
  float r = length(pos);
  float2 n = pos / max(r, .0001);
  float d = r - 1.0;
  float power = uPower;
  float busy = uBusy;
  float flow = uTraffic * power;
  // One full turn per five units of drift keeps the phase continuous when PortalFlow wraps.
  float travel = uDrift * (2.0 * PI / 5.0);
  float time = uTime * 2.5;
  float flash = uFlash;
  float act = .16 + .38 * busy + .84 * power + .22 * uPress;
  float3 cyan = float3(.518, .835, 1.);
  float3 sky = float3(.32, .79, 1.);
  float3 ice = float3(.85, .98, 1.);
  float3 sea = float3(.025, .49, .96);
  float3 blue = float3(.075, .23, .63);
  float3 col = float3(.016, .048, .077) + float3(.009, .038, .05) * min(r, 1.);
  float rim = sat(.5 + .5 * dot(n, light.xy));
  if (abs(d) < .28) {
    col += sky * (.09 + .15 * rim) * band(d, .011) + sea * (.12 + .05 * rim) * band(d, .075);
    if (busy > .001) {
      float pulse = pow(sat(.5 + .5 * dot(twice(n), axis(1.92 * time))), 6.);
      col += busy * (ice * band(d, .012) + sky * .6 * band(d, .059) + sea * .3 * band(d, .14)) * pulse;
    }
  }
  if (uStyle < .5) {
    // Silk: the two ribbons cross twice, trading their thin and broad edges.
    if (abs(d) < .33 + .33 * power) {
      float2 a = twice(n);
      float unfold = uUnfold;
      float rad = mix(.96, .882, unfold) + .025 * flash;
      float spread = .055 + .10 * unfold + .035 * flow + .065 * flash;
      float twist = .42 * time + travel + 1.1 * unfold;
      float2 wave = turn(a, -twist);
      col += sea * act * (.12 + .14 * wave.x) * band(r - rad, .24);
      for (int j = 0; j < 2; j++) {
        float s = float(j);
        float2 k = j == 0 ? wave : -wave;
        float bend = k.y + .26 * dot(twice(a), float2(sin(time * .5 + s), cos(time * .5 + s)));
        float w = .008 + spread * (.52 + .47 * k.x);
        float x = r - rad - spread * bend - .03 * s;
        float lit = sat(.46 + .47 * k.y + .18 * k.x);
        float3 tint = mix(float3(.12, .98, .84), float3(.26, .39, 1.), s);
        float3 c = mix(tint, sky, .45 + .42 * k.x);
        float q = x / w;
        float folds = .5 + .5 * sin(8. * q + 2.6 * k.y + time * .52);
        float silk = .35 + .65 * folds * folds;
        float lines = .5 + .5 * sin(q * 33. + k.y * 5. + .4 * time);
        col += act * c * (.2 + .62 * lit) * band(x, w) * (.44 + .6 * silk + .16 * lines);
        col += act *
               (c * .34 * band(x, .115) + ice * (.27 + .78 * lit) * band(x + w * .67, .007) +
                c * .63 * band(x - w * .58, .005)) *
               (.44 + .72 * lit);
        col += c * act * (.27 + .45 * flow) * band(x + w * .67, .04) * (.6 + .4 * k.y);
      }
      col += ice * band(d, .005) * (.2 + .65 * power) * rim;
    }
  } else if (uStyle < 1.5) {
    // Eclipse: slide the dark disc over a corona and sweep a flare along its edge.
    float lock = uUnfold;
    float2 sun = turn(float2(-.74, .673), .25 * sin(.37 * time) + uTilt.x * .52 + .17 * sin(travel));
    float2 shadow = pos + sun * (.11 * busy + .03 * power + .07 * flash);
    float e = length(shadow) - .972;
    float shine = .55 + 1.12 * pow(sat(dot(n, sun)), 5.) + .35 * pow(1. - rim, 5.);
    if (e > -.01) {
      float ray = fbm(noise, n * 26. + time * .22) * .6 + fbm(noise, n * 78. - time * .15) * .26 +
                  fbm(noise, n * 137. + time * .3) * .14;
      float corona = .85 * fbm(noise, n * 4.7 - float2(.12 * time, .15 * sin(travel))) + .3 * ray;
      float3 coronaColor = mix(float3(.11, .43, 1.), float3(.21, .89, 1.), corona);
      col += act * coronaColor * band(d, .18) * .3;
      col += act * coronaColor * shine * band(d, .045 + .21 * corona * corona + .08 * flow) * (.32 + .76 * ray);
      col += act * (sky * .62 * band(d, .061) + ice * band(d, .023)) * shine;
    }
    col =
        mix(col, float3(.012, .039, .073) + blue * (.064 + .18 * rim) * exp(-abs(e) * 9.), 1. - smoothstep(-.005, .004, e));
    col += ice * band(e, .007) * act * (.3 + shine * .6);
    if (power + busy > .001) {
      float2 point = turn(sun, -1.5 * (1. - lock));
      float2 b = pos - point;
      float flare = length(b);
      col += (power + busy) * (.67 + 2. * flash) *
             (ice * band(flare, .058) + sky * .66 * band(flare, .16) + ice * .71 * band(b.y, .009) * band(b.x, .33));
    }
    col += sky * band(d, .014) * act * .45;
  } else if (uStyle < 2.5) {
    // Orbits: foreshortened tracks brighten as they pass in front.
    if (abs(d) < .30 + .39 * power + .18 * busy) {
      float settle = uUnfold;
      float orbit = time * .29 + travel + 1.9 * settle;
      col += act * (sea * .26 * band(d, .18) + sky * .52 * band(d, .013) + blue * .3 * band(d + .1, .12));
      for (int i = 0; i < 3; i++) {
        float s = float(i);
        float2 q = turn(pos, orbit + 2.0944 * s + .26 * uTilt.x);
        float spread = .68 + .07 * cos(orbit * 2. + s * 1.7) + .1 * uTilt.y;
        float b = mix(.95, spread, sat(.4 * busy + .6 * power + .4 * settle));
        float a = 1. + (.19 + .08 * flash) * (.5 * busy + power);
        float2 u = q / float2(a, b);
        float x = (length(u) - 1.) * b;
        float lit = .5 + .5 * sin(2.4 * u.x + 1.8 * s + .5 * time);
        float front = smoothstep(-.2, .3, u.y);
        float3 c = mix(float3(.13, .4, 1.), float3(.33, .99, .98), .5 + .5 * cos(s * 2.1));
        float intensity = (.19 + .81 * front) * (.32 + .68 * lit) * act;
        col += intensity * (c * .45 * band(x, .082) + c * band(x, .024) * .67 + ice * band(x, .008) * 1.15 +
                            c * band(x + .033, .004) * .7);
        if (power > .001) {
          float theta = 1.7 * s + .44 * time + travel;
          float dotDist = length(u - float2(cos(theta), sin(theta)));
          col += power * (.5 + .7 * flow) * (ice * 1.8 * band(dotDist, .026) + c * .83 * band(dotDist, .09));
        }
      }
    }
  } else {
    // Aurora: mirror the two curtains in the water below the horizon.
    col += act * (sky * band(d, .01) * .85 + sea * band(d, .07) * .37 + blue * band(d, .2) * .32);
    if (r < 1. && power + busy > .001) {
      float2 q = pos + .06 * uTilt;
      float rise = uUnfold;
      float horizon = -.46;
      float water = max(0., horizon - q.y);
      q.y += 2. * water;
      if (water > 0.) q.x += water * .19 * (fbm(noise, float2(q.x * 5., water * 96. + time)) - .5);
      float mask = (1. - smoothstep(.94, 1., r)) * (power + .62 * busy);
      float open = .07 + .28 * busy + .92 * rise;
      float3 aurora = float3(0.);
      for (int i = 0; i < 2; i++) {
        float s = float(i);
        float x = q.x + s * .32;
        float y = q.y - (.015 + .18 * s + .19 * sin(x * 3.9 + time * .48 + s * 2.) + .084 * sin(7.1 * x - .42 * time + s) +
                         .21 * x) *
                            open;
        float a = x + .18 * y + .19 * sin(3.8 * x + .32 * time) + .12 * sin(travel);
        float curtain = .26 + .54 * fbm(noise, float2(32. * a, time * .5)) + .33 * fbm(noise, float2(104. * a, time * .22));
        float height = (.21 + .45 * fbm(noise, float2(a * 4., time * .3)) + .15 * flow) * open;
        float curtainBand = band(y, height) * smoothstep(-.105, .08, y);
        float3 hue = mix(float3(.09, 1., .72), float3(.38, .24, 1.), sat(.45 + .53 * sin(3.8 * x + .45 * time + 2. * s)));
        aurora +=
            hue * curtainBand * curtain * 1.32 + mix(hue, ice, .24) * band(y, .028 + .018 * s) * (.17 + .21 * curtain);
      }
      float stars = step(.987, hash(floor(q * 48.))) * band(length(fract(q * 48.) - .5), .125);
      float shade = .17 + .83 * smoothstep(.24, .87, abs(q.x) + .56 * abs(pos.y));
      col +=
          mask * (aurora * shade + ice * stars * .8) * mix(1., .26 + .18 * sin(water * 200.), smoothstep(0., .028, water));
      col += mask * sky * .32 * band(pos.y - horizon, .006) * band(pos.x, .75);
    }
  }
  col += sea * flash * .43 * band(r - .91, .22);
  col += blue * .10 * uBreath * power * band(d, .14);
  // Traffic highlights follow the rim. Only active transfers light up its two opposing streams.
  if (flow > .001 && abs(d) < .16) {
    float glints = 0.;
    for (int i = 0; i < 6; i++) {
      float4 packet = uniforms.packets[i];
      glints += pow(sat(dot(n, packet.xy)), 72.);
    }
    col += sky * flow * glints * (.24 * band(d, .018) + .12 * band(d, .075));
    for (int i = 0; i < 3; i++) {
      float4 drop = uniforms.ripples[i];
      if (drop.w > 0.) {
        float wave = length(pos - drop.xy) - drop.z * .36;
        col += ice * flow * drop.w * .16 * band(wave, .038) * band(d, .09) * sin(PI * drop.z / 1.6);
      }
    }
  }

  // Closing: the ring's light drains inward across the portal and is swallowed by the logo.
  if (closeActive > 0.0) {
    float drain = smoothstep(0.04, 0.62, closing);
    float drainRadius = mix(radius, 0.06, drain);
    float drainR = length(p - logoP * drain);
    float drainFade = smoothstep(0.0, 0.08, closing) * (1.0 - smoothstep(0.55, 0.68, closing));
    col += ice * band(drainR - drainRadius, 0.010) * drainFade * 0.55;
    col += cyan * band(drainR - drainRadius, 0.045) * drainFade * 0.16;
  }
  if (uLogoRect.z > 0.0 && uLogoRect.w > 0.0) {
    float2 logoUV = (position - uLogoRect.xy) / uLogoRect.zw;
    float2 glyph = float2(logoUV.x * 2.0 - 1.0, 1.0 - logoUV.y * 2.0);
    float reach = dot(glyph, glyph);
    if (reach < 3.2) {
      // The logo floats in the portal: it slides with tilt over its shadow, which lies on the ring's plane and falls away
      // from the light, and it sinks a little under a press.
      glyph *= 1.0 + 0.06 * uPress;
      float2 slant = light.xy / light.z;
      float2 shadowGlyph = glyph + slant * 0.15 + uTilt * 0.11;
      float gap = uSplit * 0.17;
      float shadow = 0.5 * logoHalves(logoMask, shadowGlyph, uSpin, gap)
        + 0.25 * logoHalves(logoMask, shadowGlyph + slant * 0.06, uSpin, gap);
      col *= 1.0 - 0.3 * min(shadow, 1.0);
      glyph -= uTilt * 0.13;
      reach = dot(glyph, glyph);
      float2 spun = turn(glyph, -uSpin);
      float open = clamp(uSplit, 0.0, 1.0);
      // Light leaks through the crack between the parted crescents.
      float seamWidth = 0.03 + 0.11 * open;
      float crack = exp(-spun.x * spun.x / (seamWidth * seamWidth)) * (1.0 - smoothstep(0.35, 1.05, abs(spun.y)));
      if (open > 0.0) {
        float core = exp(-reach / (0.05 + 0.18 * open));
        float flicker = 0.7 + 0.3 * fbm(noise, spun * 3.0 + float2(t * 1.7, -t * 1.3));
        float leak = (crack * 0.55 + core * 0.65) * open * flicker * (0.5 + 0.5 * clamp(uBusy + uPower, 0.0, 1.0));
        col += mix(cyan, ice, core) * leak;
      }
      float lockFlash = smoothstep(0.0, 0.12, opening) * exp(-max(opening - 0.14, 0.0) * 9.0) * impacting;
      float swallow = closeActive * exp(-(closing - 0.62) * (closing - 0.62) / 0.006);
      col += ice * exp(-reach / 0.9) * (lockFlash * 0.45 + swallow * 0.18);

      float mask = logoCover(logoMask, glyph, uSpin, uSpinBlur, gap);
      if (mask > 0.0) {
        // The light leaves a soft spot on the glyph on the same side as its highlights on the ring.
        float2 glossCenter = slant * 0.5;
        float gloss = exp(-dot(glyph - glossCenter, glyph - glossCenter) / 0.16);
        float silk = 0.5 + 0.5 * sin(spun.x * 5.0 + spun.y * 4.0 - t * 1.8
          - dot(slant, float2(0.75, 0.55)));
        float sheen = 0.14 + 0.18 * silk + gloss * (0.34 + 0.18 * uPower + 0.08 * uBusy + 0.55 * lean);
        float3 logo = mix(cyan * 0.80, ice, clamp(sheen, 0.0, 1.0));
        float trace = pow(clamp(0.5 + 0.5 * sin(spun.x * 12.0 - spun.y * 22.0 - t * 2.2), 0.0, 1.0), 8.0);
        logo += ice * trace * uBusy * 0.055;
        logo += ice * crack * open * 0.35;
        logo = mix(logo, float3(0.96, 0.985, 1.0), clamp(lockFlash * 0.75 + swallow * 0.3, 0.0, 1.0));
        col = mix(col, logo, mask);
      }
    }
  }
  // Light past 0.85 rolls off towards white instead of clipping (the shoulder of Khronos PBR Neutral, without its toe).
  float peak = max(col.r, max(col.g, col.b));
  if (peak > 0.85) {
    float rolled = 1.0 - 0.0225 / (peak - 0.70);
    col *= rolled / peak;
    col = mix(col, float3(rolled), 1.0 - 1.0 / (0.15 * (peak - rolled) + 1.0));
  }
  return half4(half3(clamp(col, 0.0, 1.0) * opacity), half(opacity));
}
