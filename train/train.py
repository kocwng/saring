"""Latih detektor bot Saring dari CSV hasil cmd/gen (satu baris per Hold).

Split per war (train / validation / test). HistGradientBoosting adalah model
utama; LogisticRegression, dua varian rules, dan hybrid (rules_strong OR hgb)
adalah pembanding. Middleware menilai SETIAP Hold, jadi training memakai semua
baris Hold dengan sample_weight 1/(jumlah Hold session itu) supaya tiap session
berbobot 1. Evaluasi dan threshold di level session: session ter-flag kalau ada
satu Hold saja yang score-nya >= threshold. Semua pilihan (jumlah iterasi,
threshold) diambil dari validation; test hanya dibaca untuk laporan.

    uv run python train.py --data ../data/gen/sessions.csv --out ..
"""

import os

# Batasi thread OpenMP sebelum numpy/sklearn di-import: mesin kecil, agent lain jalan.
os.environ.setdefault("OMP_NUM_THREADS", "2")

import argparse
import json
import math
import platform
import sys
import time
from pathlib import Path

import numpy as np
import sklearn
from sklearn.ensemble import HistGradientBoostingClassifier
from sklearn.impute import SimpleImputer
from sklearn.inspection import permutation_importance
from sklearn.linear_model import LogisticRegression
from sklearn.metrics import average_precision_score, log_loss, roc_auc_score
from sklearn.pipeline import make_pipeline
from sklearn.preprocessing import StandardScaler

SKLEARN_PINNED = "1.9.1"  # kita membaca _predictors dan _baseline_prediction (private)
META = ["war", "session", "label", "family", "persona"]
N_FEATURES = 26
BOT_FAMILIES = ["script", "headless", "farm", "mimic"]

# Flag kecurigaan: score tidak boleh turun saat flag ini menyala (monotonic_cst +1).
MONOTONE_UP = ["ua_script", "ua_headless", "odd_headers", "no_accept_language", "asn_datacenter"]
# Feature yang bisa NaN; parity.csv wajib menguji routing NaN di kolom ini.
NAN_FEATURES = ["gap_min_log", "gap_log_mean", "gap_log_std", "fast_gap_frac", "since_seats_log", "dup_frac"]

# Rules baseline sesuai spec, ditulis sebelum melihat hasil test.
SINCE_SEATS_LIMIT_LOG = math.log1p(1000.0)
REQ_5S_LIMIT = 15
STRONG_RULES = ["ua_script_or_headless", "odd_headers"]


def parse_wars(s):
    """'1-8' atau '1,2,5-7' menjadi list int."""
    out = []
    for part in s.split(","):
        part = part.strip()
        if "-" in part:
            a, b = part.split("-")
            out.extend(range(int(a), int(b) + 1))
        elif part:
            out.append(int(part))
    return out


# ---------------------------------------------------------------- data


def load_csv(path):
    """Baca CSV. Metadata: 5 kolom META ditambah hold_idx (kalau ada); sisanya feature."""
    with open(path) as fp:
        header = fp.readline().rstrip("\n").split(",")
        if header[:5] != META:
            sys.exit(f"header CSV harus diawali {META}, dapat {header[:5]}")
        n_meta = 6 if len(header) > 5 and header[5] == "hold_idx" else 5
        names = header[n_meta:]
        war, sess, label, family, persona, hold_idx, rows = [], [], [], [], [], [], []
        for line in fp:
            parts = line.rstrip("\n").split(",")
            if len(parts) != len(header):
                sys.exit(f"baris dengan {len(parts)} kolom, header punya {len(header)}")
            war.append(int(parts[0]))
            sess.append(parts[0] + ":" + parts[1])
            label.append(int(parts[2]))
            family.append(parts[3])
            persona.append(parts[4])
            hold_idx.append(int(parts[5]) if n_meta == 6 else 0)
            rows.append([float(v) if v != "" else math.nan for v in parts[n_meta:]])
    return dict(
        names=names,
        has_hold_idx=n_meta == 6,
        X=np.asarray(rows, dtype=np.float64).reshape(-1, len(names)),
        war=np.asarray(war),
        key=np.asarray(sess),
        y=np.asarray(label),
        family=np.asarray(family),
        persona=np.asarray(persona),
        hold_idx=np.asarray(hold_idx),
    )


class Split:
    """Baris Hold satu split plus pandangan level session (kunci war:session)."""

    def __init__(self, data, mask):
        self.names = data["names"]
        self.X = data["X"][mask]
        self.y = data["y"][mask]
        self.family = data["family"][mask]
        self.persona = data["persona"][mask]
        self.war = data["war"][mask]
        self.hold_idx = data["hold_idx"][mask]
        _, first, self.gid = np.unique(data["key"][mask], return_index=True, return_inverse=True)
        self.ns = len(first)
        self.sy = self.y[first]
        self.sfamily = self.family[first]
        self.spersona = self.persona[first]
        self.swar = self.war[first]
        for a, sa in ((self.y, self.sy), (self.family, self.sfamily), (self.persona, self.spersona)):
            if np.any(a != sa[self.gid]):
                sys.exit("label/family/persona tidak konsisten di dalam satu session")
        self.holds = np.bincount(self.gid, minlength=self.ns)
        self.w = 1.0 / self.holds[self.gid]

    def smax(self, scores):
        out = np.full(self.ns, -np.inf)
        np.maximum.at(out, self.gid, scores)
        return out

    def counts(self):
        def tally(a):
            k, c = np.unique(a, return_counts=True)
            return {str(x): int(v) for x, v in zip(k, c)}

        h = self.sy == 0
        return dict(
            rows=int(len(self.y)),
            sessions=int(self.ns),
            human_sessions=int(h.sum()),
            bot_sessions=int((~h).sum()),
            rows_by_family=tally(self.family),
            sessions_by_family=tally(self.sfamily),
            sessions_by_human_persona=tally(self.spersona[h]),
            holds_per_session=dict(mean=float(self.holds.mean()), max=int(self.holds.max())),
            holds_per_bot_session_by_family={
                f: float(self.holds[self.sfamily == f].mean()) for f in BOT_FAMILIES if (self.sfamily == f).any()
            },
        )


# ---------------------------------------------------------------- threshold


def poisson_ci(k, conf=0.95):
    """CI exact (Garwood) untuk mean Poisson dengan k kejadian, tanpa scipy."""
    a = (1 - conf) / 2

    def cdf(k, lam):
        term = math.exp(-lam)
        s = term
        for i in range(1, k + 1):
            term *= lam / i
            s += term
        return s

    def solve(f, target):  # f turun monoton di lam
        lo, hi = 0.0, k + 20 + 10 * math.sqrt(k + 1)
        for _ in range(200):
            mid = (lo + hi) / 2
            if f(mid) > target:
                lo = mid
            else:
                hi = mid
        return (lo + hi) / 2

    upper = solve(lambda lam: cdf(k, lam), a)
    lower = 0.0 if k == 0 else solve(lambda lam: cdf(k - 1, lam), 1 - a)
    return lower, upper


def pick_threshold(session_scores_humans, target):
    """Threshold session-level dari score maksimum per session manusia di validation.

    k = floor(target * n) session manusia boleh ter-flag. Threshold diletakkan di
    tengah antara score tertinggi yang harus lolos (lower) dan score manusia
    berikutnya yang lebih tinggi (upper, yang terendah ter-flag; 1.0 kalau tidak
    ada). Margin gap/2 membuat selisih 1 ulp antara Go dan Python tidak pernah
    membalik keputusan di validation.
    """
    h = np.sort(session_scores_humans)[::-1]
    n = len(h)
    k = int(math.floor(target * n + 1e-9))
    if k >= n:
        sys.exit("target FPR terlalu besar untuk jumlah manusia di validation")
    lower = float(h[k])
    above = h[:k][h[:k] > lower]
    upper = float(above.min()) if len(above) else 1.0
    t = (lower + upper) / 2
    flagged = int((h >= t).sum())
    ci = poisson_ci(flagged)
    return dict(
        threshold=t,
        target_fpr=target,
        lower=lower,
        upper=upper,
        gap=upper - lower,
        n_val_human_sessions=n,
        k_allowed=k,
        val_humans_flagged=flagged,
        val_fpr=flagged / n,
        val_fpr_ci95=[ci[0] / n, ci[1] / n],
    )


# ---------------------------------------------------------------- metrics


def at_threshold(sscore, sp, t):
    """Metrik level session: session ter-flag kalau max score-nya >= t."""
    flag = sscore >= t
    y = sp.sy
    tp = int((flag & (y == 1)).sum())
    fp = int((flag & (y == 0)).sum())
    fn = int((~flag & (y == 1)).sum())
    tn = int((~flag & (y == 0)).sum())
    out = dict(
        threshold=t,
        recall=tp / max(1, tp + fn),
        human_fpr=fp / max(1, fp + tn),
        precision=tp / max(1, tp + fp),
        confusion=dict(tp=tp, fp=fp, tn=tn, fn=fn),
        recall_by_family={},
        fpr_by_persona={},
        human_fpr_by_war={},
    )
    for fam in BOT_FAMILIES:
        m = sp.sfamily == fam
        if m.any():
            out["recall_by_family"][fam] = dict(n=int(m.sum()), caught=int(flag[m].sum()), recall=float(flag[m].mean()))
    for per in np.unique(sp.spersona[y == 0]):
        m = (y == 0) & (sp.spersona == per)
        out["fpr_by_persona"][str(per)] = dict(n=int(m.sum()), flagged=int(flag[m].sum()), fpr=float(flag[m].mean()))
    for w in np.unique(sp.swar):
        m = (y == 0) & (sp.swar == w)
        if m.any():
            out["human_fpr_by_war"][str(int(w))] = dict(n=int(m.sum()), flagged=int(flag[m].sum()), fpr=float(flag[m].mean()))
    f = [v["fpr"] for v in out["human_fpr_by_war"].values()]
    out["human_fpr_war_min"] = float(min(f)) if f else 0.0
    out["human_fpr_war_max"] = float(max(f)) if f else 0.0
    return out


def row_level(scores, sp, t):
    """Pandangan sekunder per baris Hold (tanpa bobot)."""
    flag = scores >= t
    return dict(
        rows=int(len(scores)),
        pr_auc=float(average_precision_score(sp.y, scores)),
        roc_auc=float(roc_auc_score(sp.y, scores)),
        recall=float(flag[sp.y == 1].mean()),
        human_fpr=float(flag[sp.y == 0].mean()),
    )


def evaluate(row_scores, sscore, sp, t_main, t_1pct):
    return dict(
        session_pr_auc=float(average_precision_score(sp.sy, sscore)),
        session_roc_auc=float(roc_auc_score(sp.sy, sscore)),
        at_threshold=at_threshold(sscore, sp, t_main),
        at_threshold_1pct=at_threshold(sscore, sp, t_1pct),
        row_level=row_level(row_scores, sp, t_main),
    )


# ---------------------------------------------------------------- models


def rules_fire(X, names):
    """Per rule: array bool per baris. NaN since_seats tidak memicu apa-apa."""
    col = {n: X[:, i] for i, n in enumerate(names)}
    since = col["since_seats_log"]
    with np.errstate(invalid="ignore"):
        return {
            "ua_script_or_headless": (col["ua_script"] > 0.5) | (col["ua_headless"] > 0.5),
            "odd_headers": col["odd_headers"] > 0.5,
            "asn_datacenter": col["asn_datacenter"] > 0.5,
            "req_5s_gt_15": col["req_5s"] > REQ_5S_LIMIT,
            "since_seats_lt_1s": ~np.isnan(since) & (since < SINCE_SEATS_LIMIT_LOG),
        }


def rules_score(X, names, which=None):
    fires = rules_fire(X, names)
    keys = which or list(fires)
    return np.any(np.stack([fires[k] for k in keys]), axis=0).astype(np.float64)


def rules_report(sp):
    """Per rule di level session: bot per family yang kena, manusia per persona yang kena."""
    rep = {}
    for name, f in rules_fire(sp.X, sp.names).items():
        s = sp.smax(f.astype(np.float64)) > 0.5
        h = sp.sy == 0
        r = dict(
            strong=name in STRONG_RULES,
            human_fpr=float(s[h].mean()),
            human_flagged=int(s[h].sum()),
            recall=float(s[~h].mean()),
            by_family={},
            by_persona={},
        )
        for fam in BOT_FAMILIES:
            m = sp.sfamily == fam
            if m.any():
                r["by_family"][fam] = float(s[m].mean())
        for per in np.unique(sp.spersona[h]):
            m = h & (sp.spersona == per)
            r["by_persona"][str(per)] = dict(n=int(m.sum()), flagged=int(s[m].sum()), fpr=float(s[m].mean()))
        rep[name] = r
    return rep


def monotonic_cst(names):
    missing = [n for n in MONOTONE_UP if n not in names]
    if missing:
        sys.exit(f"feature untuk monotonic constraint tidak ada: {missing}")
    return [1 if n in MONOTONE_UP else 0 for n in names]


def make_hgb(args, max_iter, names):
    return HistGradientBoostingClassifier(
        loss="log_loss",
        learning_rate=args.learning_rate,
        max_iter=max_iter,
        max_leaf_nodes=args.max_leaf_nodes,
        min_samples_leaf=args.min_samples_leaf,
        l2_regularization=args.l2,
        max_bins=255,
        monotonic_cst=monotonic_cst(names),
        early_stopping=False,
        categorical_features=None,
        random_state=args.seed,
    )


def fit_hgb(args, tr, va):
    """Fit max_iter tree, pilih n_iter dengan log-loss validation (berbobot session) terkecil, lalu refit."""
    probe = make_hgb(args, args.max_iter, tr.names).fit(tr.X, tr.y, sample_weight=tr.w)
    curve = [log_loss(va.y, p[:, 1], sample_weight=va.w, labels=[0, 1]) for p in probe.staged_predict_proba(va.X)]
    n_iter = int(np.argmin(curve)) + 1
    clf = make_hgb(args, n_iter, tr.names).fit(tr.X, tr.y, sample_weight=tr.w)
    assert clf.n_iter_ == n_iter
    return clf, n_iter, curve


def make_logreg(args):
    return make_pipeline(
        SimpleImputer(strategy="median", add_indicator=True),
        StandardScaler(),
        LogisticRegression(C=args.logreg_c, max_iter=5000),
    )


def monotonic_check(clf, X, names):
    """Menyalakan tiap flag MONOTONE_UP tidak boleh menurunkan raw score (cek di validation)."""
    out = {}
    for n in MONOTONE_UP:
        i = names.index(n)
        x0, x1 = X.copy(), X.copy()
        x0[:, i], x1[:, i] = 0.0, 1.0
        d = clf.decision_function(x1) - clf.decision_function(x0)
        out[n] = dict(min_delta_raw=float(d.min()), mean_delta_raw=float(d.mean()))
        assert d.min() >= -1e-12, f"monotonic constraint dilanggar untuk {n}"
    return out


# ---------------------------------------------------------------- export


def export_trees(clf):
    if clf.n_trees_per_iteration_ != 1:
        raise SystemExit("hanya binary classification yang didukung")
    if getattr(clf, "is_categorical_", None) is not None and np.any(clf.is_categorical_):
        raise SystemExit("ada categorical feature, format JSON tidak mendukungnya")
    trees = []
    for it in clf._predictors:
        nodes = it[0].nodes
        if np.any(nodes["is_categorical"]):
            raise SystemExit("ada categorical split di tree")
        leaf = nodes["is_leaf"].astype(bool)
        trees.append(
            dict(
                feature=[(-1 if lf else int(f)) for f, lf in zip(nodes["feature_idx"], leaf)],
                threshold=[(0.0 if lf else float(v)) for v, lf in zip(nodes["num_threshold"], leaf)],
                left=[(-1 if lf else int(v)) for v, lf in zip(nodes["left"], leaf)],
                right=[(-1 if lf else int(v)) for v, lf in zip(nodes["right"], leaf)],
                missing_left=[bool(v) and not lf for v, lf in zip(nodes["missing_go_to_left"], leaf)],
                leaf=[bool(v) for v in leaf],
                value=[(float(v) if lf else 0.0) for v, lf in zip(nodes["value"], leaf)],
            )
        )
    baseline = np.asarray(clf._baseline_prediction, dtype=np.float64).ravel()
    if baseline.size != 1:
        raise SystemExit("baseline bukan skalar")
    return float(baseline[0]), trees


def walk_json(model, X):
    """Re-implementasi tree walk dari JSON di numpy, urutan jumlah sama dengan sklearn."""
    raw = np.full(X.shape[0], model["baseline"], dtype=np.float64)
    for t in model["trees"]:
        feat = np.asarray(t["feature"])
        thr = np.asarray(t["threshold"], dtype=np.float64)
        left = np.asarray(t["left"])
        right = np.asarray(t["right"])
        miss = np.asarray(t["missing_left"])
        leaf = np.asarray(t["leaf"])
        val = np.asarray(t["value"], dtype=np.float64)
        node = np.zeros(X.shape[0], dtype=np.int64)
        active = ~leaf[node]
        while active.any():
            idx = np.nonzero(active)[0]
            n = node[idx]
            v = X[idx, feat[n]]
            go_left = np.where(np.isnan(v), miss[n], v <= thr[n])
            node[idx] = np.where(go_left, left[n], right[n])
            active = ~leaf[node]
        raw = raw + val[node]
    return raw, 1.0 / (1.0 + np.exp(-raw))


def parity_rows(te, names, n_total, rng):
    """Baris parity: test acak (seperempat bot), test asli yang punya NaN, baris dengan
    kolom NaN dikosongkan secara sintetis (per kolom dan kombinasi), dan baris all-NaN."""
    nan_cols = [names.index(n) for n in NAN_FEATURES if n in names]
    n = len(te.y)
    budget_nan_real = n_total // 5
    budget_single = 60 * len(nan_cols)
    budget_combo = n_total // 10
    n_allnan = 8
    budget_random = max(0, n_total - budget_nan_real - budget_single - budget_combo - n_allnan)

    has_nan = np.nonzero(np.isnan(te.X[:, nan_cols]).any(axis=1))[0] if nan_cols else np.array([], int)
    real_nan = rng.choice(has_nan, size=min(len(has_nan), budget_nan_real), replace=False)
    bots = np.nonzero(te.y == 1)[0]
    pick_b = rng.choice(bots, size=min(len(bots), budget_random // 4), replace=False)
    rest = np.setdiff1d(np.arange(n), np.concatenate([pick_b, real_nan]))
    pick_r = rng.choice(rest, size=min(len(rest), budget_random - len(pick_b)), replace=False)
    parts = [te.X[np.sort(np.concatenate([pick_b, pick_r, real_nan]))]]

    for c in nan_cols:  # satu kolom NaN
        x = te.X[rng.choice(n, size=60, replace=True)].copy()
        x[:, c] = np.nan
        parts.append(x)
    x = te.X[rng.choice(n, size=budget_combo, replace=True)].copy()  # kombinasi acak
    for r in range(len(x)):
        cols = [c for c in nan_cols if rng.random() < 0.5]
        x[r, cols] = np.nan
    parts.append(x)
    x = te.X[rng.choice(n, size=n_allnan // 2, replace=True)].copy()  # semua kolom NaN-able kosong
    x[:, nan_cols] = np.nan
    parts.append(x)
    parts.append(np.full((n_allnan - n_allnan // 2, len(names)), np.nan))  # vector all-NaN
    return np.vstack(parts)


def fmt_float(v):
    return "" if math.isnan(v) else repr(float(v))


# ---------------------------------------------------------------- main


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--data", default="../data/gen/sessions.csv", help="CSV Hold dari cmd/gen")
    ap.add_argument("--out", default="..", help="root output: menulis model/ dan results/ di bawahnya")
    ap.add_argument("--train-wars", default="1-8")
    ap.add_argument("--val-wars", default="9-10")
    ap.add_argument("--test-wars", default="11-16")
    ap.add_argument("--target-fpr", type=float, default=0.001, help="share session manusia ter-flag maksimum di validation")
    ap.add_argument("--alt-fpr", type=float, default=0.01, help="operating point kedua (juga dipilih di validation)")
    ap.add_argument("--max-iter", type=int, default=1000, help="batas atas iterasi saat memilih n_trees")
    ap.add_argument("--learning-rate", type=float, default=0.1)
    ap.add_argument("--max-leaf-nodes", type=int, default=15)
    ap.add_argument("--min-samples-leaf", type=int, default=40)
    ap.add_argument("--l2", type=float, default=1.0)
    ap.add_argument("--logreg-c", type=float, default=1.0)
    ap.add_argument("--seed", type=int, default=0)
    ap.add_argument("--parity-rows", type=int, default=2400)
    ap.add_argument("--perm-repeats", type=int, default=5)
    ap.add_argument("--no-lofo", action="store_true", help="lewati leave-one-family-out (lebih cepat)")
    args = ap.parse_args()

    if sklearn.__version__ != SKLEARN_PINNED:
        sys.exit(f"butuh scikit-learn {SKLEARN_PINNED}, terpasang {sklearn.__version__}")
    t0 = time.time()

    data = load_csv(args.data)
    names = data["names"]
    if len(names) != N_FEATURES:
        sys.exit(f"butuh {N_FEATURES} feature, CSV punya {len(names)}")
    wars = {k: parse_wars(getattr(args, f"{k}_wars")) for k in ("train", "val", "test")}
    if set(wars["train"]) & set(wars["val"]) or set(wars["train"]) & set(wars["test"]) or set(wars["val"]) & set(wars["test"]):
        sys.exit("war train/val/test tidak boleh tumpang tindih")
    masks = {k: np.isin(data["war"], wars[k]) for k in wars}
    tr, va, te = (Split(data, masks[k]) for k in ("train", "val", "test"))
    for k, sp in (("train", tr), ("val", va), ("test", te)):
        if len(np.unique(sp.sy)) < 2:
            sys.exit(f"split {k} harus berisi manusia dan bot")

    # HGB: n_iter dari validation, threshold dari session manusia validation.
    hgb, n_iter, curve = fit_hgb(args, tr, va)
    p_va = hgb.predict_proba(va.X)[:, 1]
    ps_va = va.smax(p_va)
    th_hgb = pick_threshold(ps_va[va.sy == 0], args.target_fpr)
    th_hgb_alt = pick_threshold(ps_va[va.sy == 0], args.alt_fpr)
    t_hgb, t_hgb_alt = th_hgb["threshold"], th_hgb_alt["threshold"]

    # Baseline logistic regression dengan bobot session yang sama.
    lr = make_logreg(args).fit(
        tr.X, tr.y, standardscaler__sample_weight=tr.w, logisticregression__sample_weight=tr.w
    )
    q_va = lr.predict_proba(va.X)[:, 1]
    qs_va = va.smax(q_va)
    th_lr = pick_threshold(qs_va[va.sy == 0], args.target_fpr)
    th_lr_alt = pick_threshold(qs_va[va.sy == 0], args.alt_fpr)

    def scores(sp):
        p = hgb.predict_proba(sp.X)[:, 1]
        strong = rules_score(sp.X, names, STRONG_RULES)
        return dict(
            hgb=p,
            logreg=lr.predict_proba(sp.X)[:, 1],
            rules_broad=rules_score(sp.X, names),
            rules_strong=strong,
            hybrid=np.maximum(p, strong),  # strong = 1.0 selalu >= threshold (< 1)
        )

    thresholds = dict(
        hgb=(t_hgb, t_hgb_alt),
        logreg=(th_lr["threshold"], th_lr_alt["threshold"]),
        rules_broad=(0.5, 0.5),
        rules_strong=(0.5, 0.5),
        hybrid=(t_hgb, t_hgb_alt),
    )
    s_va, s_te = scores(va), scores(te)
    models = {}
    for name, (t_main, t_alt) in thresholds.items():
        models[name] = dict(
            validation=at_threshold(va.smax(s_va[name]), va, t_main),
            test=evaluate(s_te[name], te.smax(s_te[name]), te, t_main, t_alt),
        )
    p_te = s_te["hgb"]
    ps_te = te.smax(p_te)

    # Leave-one-family-out: n_iter dan threshold dipilih ulang tanpa family itu.
    lofo = []
    if not args.no_lofo:
        for fam in BOT_FAMILIES:
            if not (te.sfamily == fam).any():
                continue
            tr_f = Split(data, masks["train"] & (data["family"] != fam))
            va_f = Split(data, masks["val"] & (data["family"] != fam))
            m, n_f, _ = fit_hgb(args, tr_f, va_f)
            s_f = va_f.smax(m.predict_proba(va_f.X)[:, 1])
            th_f = pick_threshold(s_f[va_f.sy == 0], args.target_fpr)
            st = te.smax(m.predict_proba(te.X)[:, 1])
            mf = te.sfamily == fam
            h = te.sy == 0
            lofo.append(
                dict(
                    family=fam,
                    n_iter=n_f,
                    hit_max_iter=bool(n_f == args.max_iter),
                    threshold=th_f["threshold"],
                    test_sessions=int(mf.sum()),
                    recall_unseen=float((st[mf] >= th_f["threshold"]).mean()),
                    recall_full_model=float((ps_te[mf] >= t_hgb).mean()),
                    test_human_fpr=float((st[h] >= th_f["threshold"]).mean()),
                    session_pr_auc_family_vs_humans=float(average_precision_score(te.sy[mf | h], st[mf | h])),
                )
            )

    # Permutation importance di validation (average precision berbobot session, level baris).
    pi = permutation_importance(
        hgb,
        va.X,
        va.y,
        scoring="average_precision",
        n_repeats=args.perm_repeats,
        random_state=args.seed,
        n_jobs=1,
        sample_weight=va.w,
    )
    order = np.argsort(-pi.importances_mean)
    importance = [
        dict(feature=names[i], mean=float(pi.importances_mean[i]), std=float(pi.importances_std[i])) for i in order
    ]
    mono = monotonic_check(hgb, va.X, names)

    # Export dan cek ulang: walk JSON di numpy harus sama dengan sklearn.
    baseline, trees = export_trees(hgb)
    model = dict(
        version=1,
        kind="hgb",
        features=names,
        baseline=baseline,
        threshold=t_hgb,
        threshold_note=(
            f"session-level: at most {args.target_fpr:g} of validation human sessions (wars {args.val_wars}) "
            f"have any Hold with proba >= threshold; midpoint between {th_hgb['lower']!r} and {th_hgb['upper']!r}; "
            f"flag when proba >= threshold"
        ),
        trees=trees,
    )
    model_text = json.dumps(model, allow_nan=False, separators=(",", ":"))
    model_back = json.loads(model_text)

    rng = np.random.default_rng(args.seed)
    Xp = parity_rows(te, names, args.parity_rows, rng)
    pp = hgb.predict_proba(Xp)[:, 1]
    errs = {}
    for label, X, p in (("test", te.X, p_te), ("parity", Xp, pp)):
        raw_json, p_json = walk_json(model_back, X)
        errs[label] = (float(np.max(np.abs(raw_json - hgb.decision_function(X)))), float(np.max(np.abs(p_json - p))))
        assert max(errs[label]) <= 1e-12, f"walk JSON beda dari sklearn ({label}): {errs[label]}"

    out = Path(args.out)
    (out / "model").mkdir(parents=True, exist_ok=True)
    (out / "results").mkdir(parents=True, exist_ok=True)
    (out / "model" / "model.json").write_text(model_text + "\n")
    with open(out / "model" / "parity.csv", "w") as fp:
        fp.write(",".join(names + ["proba"]) + "\n")
        for x, p in zip(Xp, pp):
            fp.write(",".join([fmt_float(v) for v in x] + [repr(float(p))]) + "\n")

    n_nodes = [len(t["leaf"]) for t in trees]
    report = dict(
        generated_at=time.strftime("%Y-%m-%dT%H:%M:%S%z"),
        versions=dict(python=platform.python_version(), numpy=np.__version__, sklearn=sklearn.__version__),
        data=dict(
            path=str(args.data),
            has_hold_idx=data["has_hold_idx"],
            features=names,
            wars=wars,
            splits=dict(train=tr.counts(), validation=va.counts(), test=te.counts()),
            weighting="sample_weight = 1 / holds of the session (each session weighs 1)",
        ),
        evaluation_unit="session: flagged if any Hold scores >= threshold; row_level is secondary",
        hgb=dict(
            params=dict(
                learning_rate=args.learning_rate,
                max_iter_searched=args.max_iter,
                max_leaf_nodes=args.max_leaf_nodes,
                min_samples_leaf=args.min_samples_leaf,
                l2_regularization=args.l2,
                max_bins=255,
                monotonic_increasing=MONOTONE_UP,
                early_stopping=False,
                random_state=args.seed,
            ),
            n_trees=len(trees),
            hit_max_iter=bool(n_iter == args.max_iter),
            nodes_total=int(sum(n_nodes)),
            nodes_max=int(max(n_nodes)),
            val_logloss_best=float(curve[n_iter - 1]),
            val_logloss_curve=[float(c) for c in curve],
            monotonic_check_val=mono,
        ),
        logreg=dict(params=dict(imputer="median+missing_indicator", scaler="standard", C=args.logreg_c)),
        rules=dict(
            rules_broad="ua_script or ua_headless or odd_headers or asn_datacenter or req_5s > 15 or since_seats < 1000 ms",
            rules_strong="ua_script or ua_headless or odd_headers",
            hybrid="rules_strong OR hgb (session flagged if either flags any Hold; hgb threshold)",
            per_rule_test=rules_report(te),
        ),
        threshold=dict(
            chosen_on="validation human sessions (max score per session)",
            hgb=th_hgb,
            hgb_alt=th_hgb_alt,
            logreg=th_lr,
            logreg_alt=th_lr_alt,
        ),
        models=models,
        leave_one_family_out=lofo,
        permutation_importance_val=importance,
        export=dict(
            json_walk_max_abs_err_test=dict(raw=errs["test"][0], proba=errs["test"][1]),
            json_walk_max_abs_err_parity=dict(raw=errs["parity"][0], proba=errs["parity"][1]),
            parity_rows=int(len(Xp)),
            parity_rows_with_nan=int(np.isnan(Xp).any(axis=1).sum()),
        ),
        seconds=round(time.time() - t0, 1),
    )
    (out / "results" / "train-report.json").write_text(json.dumps(report, indent=2, allow_nan=False) + "\n")
    print_summary(report)


def print_summary(r):
    s = r["data"]["splits"]
    for k in ("train", "validation", "test"):
        x = s[k]
        print(f"{k:10} {x['rows']:7} Hold rows  {x['sessions']:6} sessions ({x['bot_sessions']} bot)  "
              f"holds/session {x['holds_per_session']['mean']:.2f} max {x['holds_per_session']['max']}")
    h = r["hgb"]
    print(f"hgb  {h['n_trees']} trees, {h['nodes_total']} nodes, val logloss {h['val_logloss_best']:.5f}"
          + ("  (PERINGATAN: kena --max-iter)" if h["hit_max_iter"] else ""))
    for name in ("hgb", "logreg"):
        t = r["threshold"][name]
        print(f"threshold {name:6} {t['threshold']:.6g}  gap {t['gap']:.3g}  val humans flagged "
              f"{t['val_humans_flagged']}/{t['n_val_human_sessions']}  FPR CI95 "
              f"[{t['val_fpr_ci95'][0]:.5f}, {t['val_fpr_ci95'][1]:.5f}]")
    print()
    print("test, session level (flag if any Hold >= threshold)")
    hdr = f"{'':13} {'PR-AUC':>7} {'ROC-AUC':>8} {'recall':>7} {'humFPR':>8} {'war min..max':>15}   "
    print(hdr + " ".join(f"{f:>8}" for f in BOT_FAMILIES) + f"   {'rec@1%':>7} {'FPR@1%':>7}")
    for name, m in r["models"].items():
        t = m["test"]
        a = t["at_threshold"]
        b = t["at_threshold_1pct"]
        fams = " ".join(f"{a['recall_by_family'].get(f, {}).get('recall', float('nan')):8.3f}" for f in BOT_FAMILIES)
        print(f"{name:13} {t['session_pr_auc']:7.4f} {t['session_roc_auc']:8.4f} {a['recall']:7.3f} "
              f"{a['human_fpr']:8.5f} {a['human_fpr_war_min']:7.4f}..{a['human_fpr_war_max']:.4f}   {fams}   "
              f"{b['recall']:7.3f} {b['human_fpr']:7.4f}")
    print()
    personas = list(r["models"]["hgb"]["test"]["at_threshold"]["fpr_by_persona"])
    print("human sessions flagged per persona (test)")
    print(f"{'':13} " + " ".join(f"{p:>14}" for p in personas))
    for name, m in r["models"].items():
        fp = m["test"]["at_threshold"]["fpr_by_persona"]
        print(f"{name:13} " + " ".join(f"{str(fp[p]['flagged']) + '/' + str(fp[p]['n']):>14}" for p in personas))
    print()
    print("rules_broad per rule (test sessions): human flagged / bot recall")
    for k, v in r["rules"]["per_rule_test"].items():
        print(f"  {k:22} humans {v['human_flagged']:5} ({v['human_fpr']:.4f})  bots {v['recall']:.3f}"
              + ("  [strong]" if v["strong"] else ""))
    print()
    print("row level (secondary): " + "  ".join(
        f"{n} rec {m['test']['row_level']['recall']:.3f} fpr {m['test']['row_level']['human_fpr']:.5f}"
        for n, m in r["models"].items() if n in ("hgb", "logreg")))
    if r["leave_one_family_out"]:
        print()
        print("leave-one-family-out (test session recall on unseen family vs full model)")
        for x in r["leave_one_family_out"]:
            print(f"  {x['family']:9} unseen {x['recall_unseen']:.3f}  full {x['recall_full_model']:.3f}  "
                  f"human FPR {x['test_human_fpr']:.5f}  n_iter {x['n_iter']}")
    print()
    print("top permutation importance (val, weighted average precision drop)")
    for x in r["permutation_importance_val"][:8]:
        print(f"  {x['feature']:22} {x['mean']:.4f} ± {x['std']:.4f}")
    e = r["export"]
    print(f"\nexport ok: JSON walk max err test {e['json_walk_max_abs_err_test']['proba']:.1e}, parity "
          f"{e['json_walk_max_abs_err_parity']['proba']:.1e}; parity rows {e['parity_rows']} "
          f"({e['parity_rows_with_nan']} with NaN); {r['seconds']} s")


if __name__ == "__main__":
    main()
